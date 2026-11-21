# Canonical EVM runtime provisioning runbook

This runbook is the whole procedure for admitting a canonical EVM runtime: the
confirmation policy, the chain-neutral API surface, deposit-wallet allocation
and, for outbound activation, the withdrawal lane. It has no companion design
document — every value it asks you to record is named in the steps below, and
the sign-off record is yours to keep, not a form this repository ships.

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
  Off mainnet the application idempotently seeds missing identity, policy and
  native-asset rows and an exact EVM signer binding. On mainnet it seeds a
  built-in network's identity, native asset, allowlist revision 1 and
  confirmation policy only at the depth `ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED`
  or `BSC_CANONICAL_CONFIRMATIONS_APPROVED` approves by value (section 4), and
  nothing for a dynamic network. `MODE=mainnet` never creates a signer binding:
  that row requires an approved operator change with a second reviewer
  (section 2A).
- Use bound parameters or the quoted `psql` variables shown below. Enable
  `ON_ERROR_STOP`. Require exactly the documented row count before committing.
- Do not edit or delete immutable runtime-identity, signer-binding, allowlist,
  or confirmation-policy rows. Do not delete/rewind scanner checkpoints to make
  startup pass.
- `MODE` must be exactly `testnet` or `mainnet`. It is the one root authority
  for every chain; no chain-specific setting may override it. Configuration is
  validated before opening the database and is revalidated by `App.New`.
- A configured EVM network needs `EVM_CANONICAL_ENABLED=true`, the default, in
  every mode. `EVM_OUTBOUND_ENABLED` and `EVM_SWEEP_ENABLED` compose on mainnet
  as on testnet; payouts without a sweep lane draw on a treasury you fund
  yourself. Mainnet mounts no sweep route, so its sweep policies are set with
  `fiatless set-sweep-policy` (`listing-a-token.md`, Sweeping). Canonical provisioning occurs before
  wallet allocation is composed. The admitted task set must contain only the
  exact `canonical-evm-*` plan described below.
- A misconfigured network is left out, not fatal: the process starts with every
  other network and chain, and `/readyz` answers `degraded` with a `chains`
  check naming each one left out and why. A left-out network is not an
  activation; see section 8.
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
- confirmation policy UUID, version, mode, and count/target (for a built-in
  network on mainnet, the approved count of section 4);
- actor and reason strings;
- every runtime/schedule value this runbook sets;
- every `EVM_OUTBOUND_*` value, the exact policy JSON and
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

Record a redacted environment manifest and resolve every shared setting listed
below in your own sign-off record. At minimum:

- set `MODE=mainnet` and `EVM_CANONICAL_ENABLED=true` for a mainnet activation;
- record `EVM_SWEEP_ENABLED` and `EVM_OUTBOUND_ENABLED`; sweeping prices its
  transfers with the payout policies, so it needs outbound on: without it every
  network skips its sweep lane, deposits still run, nothing is swept, and
  `/readyz`'s `money_lanes` names each network with the setting. Where outbound
  runs, provide strict `EVM_OUTBOUND_POLICIES_JSON` with exactly one approved entry for every
  configured EVM chain ID. A network without a valid entry is left out alone,
  and an entry for a chain that is not configured is ignored with a warning.
  An entry that does not decode is skipped with a warning, so its network is
  left out as missing a policy; a value that is not a JSON array keeps every
  network's deposits with payouts and sweeping off, and `/readyz` says so;
- record `EVM_OUTBOUND_POLL_INTERVAL` even when it equals its default; a
  default is not mainnet approval. The four outbound tasks' cadences derive
  from it, and the lease, observation, broadcast and retry timings are fixed in
  code;
- select an explicit `EVM_CANONICAL_TERMINAL_VERIFIER`: `node_state` (the
  one accepted on mainnet, see section 5) or the weaker
  `provider_boundary_block` proxy; unset or unknown, every EVM network is left
  out;
- configure built-in node endpoints/rates; `ETHERSCAN_API_KEY` is needed only
  when the verifier is not `node_state`, which never asks an indexer, and a
  built-in network without it is then left out;
- configure the three dynamic profile catalogs and keep the selected profiles in
  the same environment as root `MODE` (admission is bounded by a fixed 15s
  timeout and 32 networks; above that, no dynamic network is admitted);
- record `EVM_MAX_REORG_DEPTH` and `EVM_HISTORY_MAXIMUM_ATTEMPTS` even when the
  approved value equals a code default (the depth also bounds a payout's nonce
  evidence, and a proof taken before the depth was raised still stands under the
  depth it names: see **FailedPayoutLanded** in `lane-backlog-alerts.md`); the
  scanner/watchdog/confirmation
  schedule (the live scanner polls every 10 s, BSC's every 3 s), the checkpoint
  age and the history worker timings are fixed in code and need no recording;
- record each network's node rate (`ETHEREUM_RPS`, `BSC_RPS`, a node profile's
  `rps`) and, where set, its scanner prefetch depth
  (`ETHEREUM_SCANNER_PREFETCH_DEPTH`, `BSC_SCANNER_PREFETCH_DEPTH`, a node
  profile's `scanner_prefetch_depth`; unset keeps 8, allowed 0..64). A
  variable outside that range or not a whole number leaves out only its
  network; a bad profile value fails the profile catalog, which leaves out
  every dynamic network; a malformed `ETHEREUM_RPS` or `BSC_RPS` still leaves
  out every EVM network. Size both with section 5A;
- keep `HISTORY_BACKFILL_WORKER_ENABLED=true`; canonical configuration rejects
  a disabled worker;
- treat `EVM_CANONICAL_CONFIRMATIONS` only as a non-mainnet seeding input. It
  never overrides an immutable database policy and has no mainnet effect;
- on mainnet, record `ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED` and
  `BSC_CANONICAL_CONFIRMATIONS_APPROVED`, the depth each built-in network's
  first policy is seeded at (section 4).

`EVM_WALLET_SYNC_ENABLED`, `EVM_WALLET_SYNC_CONFIRMATIONS`,
`ETHERSCAN_PAGE_SIZE` and `ETHERSCAN_MAX_PAGES_PER_RUN` no longer exist: they
belonged to the superseded recurring wallet-sync engine, which has been
deleted along with its settings. Setting them has no effect. Under
`provider_boundary_block`, canonical history reuses only `ETHERSCAN_API_KEY`,
`ETHERSCAN_BASE_URL` and `ETHERSCAN_RPS`; its historical shape is fixed in code
at page size `100`, start block `0`, `txlist + tokentx`, with internal traces
disabled. Under `node_state` no indexer client is composed at all.

Each chain's task set is checked on its own before anything is scheduled. An
enabled chain that returns no tasks, or an EVM plan that differs from the one
below, leaves that chain out and names it in `/readyz`; the other chains still
schedule. A task-provider panic, an invalid name, function, timeout or cycle,
or a duplicate name across the whole plan still stops the process before the
first task is registered. The EVM plan is one `canonical-evm-live-`,
`canonical-evm-confirmation-`, `canonical-evm-watchdog-`,
`canonical-evm-custody-evaluation-` and `canonical-evm-treasury-custody-` task
per admitted network, each suffixed with its blockchain UUID, plus one global
`canonical-evm-history-backfill`. Enabling
outbound adds the four global `canonical-evm-withdrawal-broadcast`,
`-settlement`, `-recovery` and `-reconciliation` tasks, and a composed sweep
lane adds its own `canonical-evm-sweep-*` tasks. An application with no
enabled task provider may intentionally be API-only; an enabled provider cannot
silently return no tasks.

## Dynamic EVM metadata schema v1

The schema-v1 record, the three profile catalogs, the admission limits and the
transport rules are documented once, in the README section "Dynamic EVM schema
v1"; this runbook does not restate them.

### Testnet Back Office staging

The operator-facing steps for the console dialog, its preconditions and how
to verify the chain afterwards are in
[`adding-an-evm-chain-from-the-console.md`](adding-an-evm-chain-from-the-console.md).

Outside mainnet, an API key with `admin:chains` may call
`POST /api/v1/blockchains`. The Back Office form sends only schema-v1 public
values and signer/node/indexer profile IDs; it never sends an environment name,
mnemonic, passphrase, raw RPC URL, provider/RPS override, or API-key value. The
handler strictly validates the request, rejects the four reserved built-in chain
IDs, requires explicit `native_decimals=18`, derives the selected signer, and
performs the RPC chain-ID probe within the fixed 15s admission timeout. It then
derives deterministic IDs from `evm-<chain_id>`, takes a transaction-scoped
advisory lock, and creates or verifies the exact coin, logical chain, EVM
blockchain metadata, and native token in one transaction.

An identical replay is idempotent, a different immutable value is a conflict, a
late failure rolls the whole aggregate back, and concurrent identical requests
serialize. Success is HTTP `202` with `status=pending_restart`, the deterministic
blockchain ID, and a metadata digest. It does not hot-load the new network. On a
controlled restart, the process must still resolve all references and pass node,
signer, migration-1 binding, canonical provisioning, and task-plan admission; a
network that fails its own checks is left out and named in `/readyz` while the
others start. The route is not mounted on mainnet.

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

A built-in network needs no insert: its first start writes the identity, on
mainnet once its depth is approved (section 4). The template is for a dynamic
network on mainnet. It validates the EIP-155 reference before inserting. It uses one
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

The doors for a scanner waiting on its node work on a dynamic network as on
Ethereum and BSC: `fiatless reanchor` ("A gap no node you can reach serves" in
5A) and `fiatless evm-untraceable-pass` ("A block its node cannot trace") read
the network's configured node the way the `api` composes it, from the active
row's schema-v1 metadata and the node profile it names (the variable in
`rpc_url_env`), and check that it serves the row's chain ID. Run them with the
`api`'s environment: in a process where the row does not compose (another
`MODE`, a missing profile or variable) the door refuses, naming why, and opens
no node.

## 3. Inspect the allowlist; do not mutate it

The runtime chooses the newest activated revision, then validates every
manifest entry against `chain_assets`. A built-in network's revision 1, its
native coin alone, is written by its first start (on mainnet at its approved
depth, section 4); each token admission publishes the next revision
([listing-a-token.md](listing-a-token.md)). No statement here writes a dynamic
network's native asset or first revision, so a dynamic network does not
compose on mainnet yet. Inspect exactly the newest revision:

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
an explicitly reviewed later immutable revision; never update or delete a
published revision.

## 4. Insert and activate a confirmation policy

On mainnet a built-in network's first policy is seeded at its first start, at
the count `ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED` or
`BSC_CANONICAL_CONFIRMATIONS_APPROVED` gives by value, in plain decimal digits.
Neither has a default. Each has a floor: 64 on Ethereum, which finalizes a
block about two epochs (64 slots) after it, and 3 on BSC, whose fast finality
makes a block final once its child is justified, which the grandchild's votes
prove. Both have the console's ceiling of 1000, past which a count is a typo.
The approval is read at every start, not only the first: unset, below its
floor, above the ceiling or not a plain decimal (`012`, `0x40`), the network is
left out and `/readyz` names the setting, even after its head was rotated to a
`safe_tag` or `finalized_tag` policy. Once written the policy governs: a
changed approval changes nothing, so a different depth is a rotation (below).
Only a valid approval that differs from a count head is merely warned: the
start logs one `WARN` naming the network, the setting and both counts, and
refuses nothing; after a rotation to another count, restate the approval at
it. A `safe_tag` or `finalized_tag` head is not compared. The pilot's values
are in [mainnet-launch-checklist.md](mainnet-launch-checklist.md), section 3.

### First policy for a network

For a dynamic network on mainnet.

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

Record the exact policy UUID/version in your mainnet sign-off record. A count
such as TRON's test fixture `19` is not inherited by EVM and is never a universal
mainnet default.

## 5. Prepare node, indexer, and terminal coverage

For each configured network, prove all of these before calling `Provision`:

1. The node's `eth_chainId` equals the migration-1 `eip155` reference.
2. `latest` returns a non-zero header identity.
3. If the policy is `safe_tag`, the node returns a valid standard `safe` header.
4. If the policy is `finalized_tag`, the node returns a valid standard
   `finalized` header.
5. Under `provider_boundary_block`, the historical client implements normal
   transaction and ERC-20 log capabilities for the same numeric chain ID.
   `node_state` composes no historical client.
6. Under `provider_boundary_block`, the terminal verifier is called for both
   `evm_txlist` and `evm_tokentx` with the exact planned
   UUID/chain/provider/position/hash/revision request, and returns matching
   evidence indexed through at least that position. `node_state` proves one
   wallet at a time, so this network-wide preflight skips it without a node
   call.

7. The node answers `eth_getCode` for the GasPriceOracle predeploy, which
   decides whether the network is OP-stack (see [OP-stack networks](#op-stack-networks)).

A network that fails any of these at startup is left out, and `/readyz` names
it; the others are provisioned without it.

Two verifiers are selectable, and they prove different things.

`node_state` is the verifier accepted on mainnet, and the one
`production.env.reference` sets. It proves a wallet this deployment allocated
from the network's own node. It reads the account at the live scanner's latest
block C, bound to C's hash with `requireCanonical`, and requires all of these:
the frozen boundary B is still the node's block at its height; C is at or above
B; the nonce is 0; there is no code; and every balance of the job's assets
equals what the ledger credits the wallet through C, in any confirmation state.
Nonces only grow, so nonce 0 at C covers B too, and every walk checks it, a
resumed one included. A deposit the scanner recorded before activation is
linked to the wallet on a page of its own before the proof counts it. Reading
at C instead of B keeps the proof inside the recent state a non-archive node
still serves; a node that serves no recent state fails the wallet with
`history_evm_node_state_unservable` on the job's last attempt. The refusals are
named: `history_evm_node_state_balance_mismatch`, `_nonce_nonzero`,
`_code_present` and `_boundary_reorged`. `fiatless history-resume` refuses a
wallet that failed on `_nonce_nonzero` or `_code_present`, because that address
was never fresh; the Count covers its balance. An address this deployment did
not allocate has no history floor and is never certified.

`provider_boundary_block` checks that the provider serves the exact boundary
block/hash but cannot prove account or log index completeness below it, so on
mainnet it never certifies completion. A future strong indexer verifier's
documented contract must cover complete stream results from the fixed
historical start block `0` through its returned `indexed_through` position.

Do not record endpoint credentials or raw provider responses. Record a redacted
test ID, provider documentation reference, position/hash, time, latency, and
pass/fail result.

On mainnet, select `node_state`. `provider_boundary_block` still composes
there, but every deposit wallet's history then fails as
`history_evm_terminal_coverage_unprovable`, so none is ever certified or swept.
Setting either value is configuration, not approval, and testnet use does not
grant mainnet approval.

## 5A. Node requirements and scanner throughput

The live scanner reads every block in full, in order: the block, its receipts,
and, for a block with transactions, its traces. A trace replays the block
against the state before it, so the node must still hold that state when the
scanner gets there. Three things decide whether a network keeps up.

**A trace method.** `debug_traceBlockByNumber` with `callTracer`, or
`trace_block`. A network keeps the method its blocks were read with (see "One
method per network" below); for a network that has none yet, the runtime asks
the node which one it answers, on the head block, when the network composes,
and a node that does not answer then is asked again at the first block with
transactions. Only an answer that the method is missing counts: JSON-RPC
`-32601`, or a message that names the method (`the resource trace_block is
not available`, `Method trace_block not allowed`). A
refusal that names no method decides nothing: a bare HTTP 403, 404, 405 or 501
(the node client drops every HTTP error body, so PublicNode mainnet's
`trace_block` 403 `Archive requests require a personal token`, given even for
a new block, is one), or `upstream service not available`. The scanner then
fails that block as `evm_node_trace_refused`, on mainnet and testnet alike,
commits nothing, and asks again next cycle; so does a method that answered
before and now answers missing or refused. `/readyz` names it under
`money_lanes`, and `task_health.last_error` names the refused method. A node
that answers neither:

- on mainnet composes, but the scanner fails every block with transactions as
  `evm_node_no_trace_method` and commits none of them; `/readyz` names it under
  `money_lanes` and `chains`. Both methods are asked again at every such
  block, so a node that starts answering one is read from the next cycle with
  no restart;
- on testnet runs, and `/readyz` `chains` says `composed with gaps --
  network eip155:<id> answers neither debug_traceBlockByNumber nor trace_block:
  native value sent from contracts is not credited`. Deposits sent by a
  contract (Safe, ERC-4337 wallets) are missed on that network until a restart
  finds a trace method.

Recovery is the same in both modes, and for a refusal that persists: point the
network at a node that answers a trace method and recreate the `api` with
`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api` (a
`restart` or a plain `up -d` can keep the old value, so the old node stays).

**One method per network.** The two methods number an internal transfer
differently: `trace_block` leaves out calls to precompiles, which `callTracer`
counts, so Ethereum tx `0xfbc28470` is `:trace:0_0_1` under one and
`:trace:0_0_0` under the other. The number is part of the event key, so the
same payment read with the other method would be a second event. Each block
records the method it was read with in `chain_blocks.metadata.trace_method`,
and a restart reads with the method of the checkpoint's last block without
asking the node. When that method stops answering (missing or refused; never
a timeout, a 5xx or pruned state), the block waits as `evm_node_trace_refused`,
with `kept until the node confirms block <N>` in `task_health.last_error`,
until the node confirms block N under the network's confirmation policy (that
many blocks on its head, or the safe or finalized tag at N). Then the scanner
asks the node again, the recorded method first, and goes on with the one it
answers. Do not move a network between a `callTracer` node and a
`trace_block`-only node while it has unconfirmed blocks, and keep one node
implementation per network: two implementations of one method can number
precompile calls differently, which the record cannot see. Move during a quiet
period, when `SELECT count(*) FROM chain_transactions WHERE blockchain_id =
'<id>' AND state IN ('detected', 'confirming')` returns 0.

**State for the scanner's worst lag.** A full geth-family node keeps the state
of its last ~128 blocks. The scanner's lag grows during every outage (a
restart, a deploy, a database or node hiccup) by outage × block rate, and once
its next block is older than the node's state window, every trace of it fails
until an operator changes the node. On Ethereum 128 blocks are about 25
minutes; on BSC, measured on the testnet data-seed node on 2026-09-30, the
window is ~125 blocks, 56 seconds. **BSC needs an archive node, or a provider
plan that traces blocks at least as old as the longest outage you accept.**

**State at the confirmed block.** The payout lane reads the treasury's account
nonce at the scanner's newest block, and proves a nonce taken at the block the
network's confirmation policy calls confirmed (the count, or the safe or
finalized tag, behind the scanner's tip); a full node keeps both while that
block is inside its state window. A proof read there counts once its block has
sunk below `EVM_MAX_REORG_DEPTH` while still canonical, about
`EVM_MAX_REORG_DEPTH` + 1 blocks after the transaction it proves mines (128 by
default: about 26 minutes on Ethereum, about a minute on BSC). The treasury
nonce gate first asks at the newest block already below that depth, on every
cycle while payouts wait, where an archive node answers and an answer equal to
the pending count counts at once; a full node refuses that read and is asked at
the confirmed block instead. Before either adoption the gate also reads the
nonce at the confirmed block, and an answer there above the pending count holds
the payouts instead. With a count at or below the gateway's next nonce it reads
there too, once a cycle while payouts wait: an answer above that next nonce
holds the payouts, and a read the node refuses or does not finish leaves them
signed at that next nonce without the check, warned once per outage.

**Rate.** The node client's limiter (`*_RPS`, a profile's `rps`) is shared by
every lane of that network on a replica, and each replica has its own: set it
to the provider plan's rate divided by the replicas, or two replicas draining a
sweep backlog together send twice the plan and the provider refuses the
scanner's requests too. The replica holding the scanner then has only that
share, so buy a plan of at least the rate below times the replicas. On a
replica, the scanner's requests go ahead of the sweep lanes' bursts: a scanner
request waits behind at most one of theirs. Behind the head the scanner spends about three
requests per block (block, receipts, trace; plus one head read a second), so it
catches up at about RPS ÷ 3 blocks a second. Catching up at three times the
chain's block rate needs RPS ≥ 9 × blocks per second. The prefetch keeps
`scanner_prefetch_depth` blocks in flight: with ~130 ms per call a block read
takes ~0.4 s, so the default 8 allows ~20 blocks a second; raise it only for a
slow or distant node or a chain faster than that.

| Network | Block time | Trace method | State the node must keep | RPS for 3× catch-up (estimate) |
| --- | --- | --- | --- | --- |
| Ethereum 1, Sepolia 11155111 | 12 s | either | worst outage; full node ≈ 25 min | ≥ 1 (default 10) |
| BSC 56, BSC testnet 97 | 0.45 s | either | worst outage; archive | ≥ 20 |
| Base 8453, Base Sepolia 84532 | 0.2 s | either | worst outage; archive (128 blocks ≈ 26 s) | ≥ 45, prefetch ≥ 8, count ≥ 64 |
| OP Mainnet 10, other 2 s OP-stack L2s, Polygon | 2 s | either | worst outage; full node ≈ 4 min | ≥ 5 |
| Arbitrum (0.25 s) | 0.25 s | either | worst outage; archive | ≥ 36, prefetch ≥ 16 |

An OP-stack chain changes its block time by upgrade: Base went from 2 s to a
block every 200 ms on 2026-11-05 (its Denim upgrade, 40M gas a block), and
others run at 1 s or 0.25 s. Measure a network's block time before you
provision it and after each of its upgrades, on its node: read `timestamp` of
the head block and of the block 1,000 below it (`eth_getBlockByNumber`); their
difference in seconds is the block time in milliseconds. Size `rps` by the
formula above. On Base that node must trace five blocks a second, every lane's
calls share the profile's `rps`, and with the 10 s poll a console-added network
keeps, each drain opens about 50 blocks behind: a count policy below that holds
payouts and sweeps at each drain until the scanner is back inside the count,
and a tag policy holds them until it is at the head, so give such a network a
count of at least 64.

Measured free testnet endpoints (2026-09-30): BSC testnet
`data-seed-prebsc-{1,2}-s{1,2}.bnbchain.org:8545` answer receipts and
`callTracer` for recent blocks only, and allow about 10,000 requests per 5
minutes per IP, so `BSC_RPS=25` is the most they carry. No free BSC endpoint
serves old state. Base Sepolia and OP Sepolia on PublicNode answer
`trace_block`; no free Polygon Amoy or Arbitrum Sepolia endpoint traces.

Measured throughput on BSC testnet (block rate 2.22 blocks/s), data-seed node,
a test database, prefetch 8, bursts from ~100 blocks behind to the head (the
node's state window caps any backlog, so a run sums bursts):

| Build | RPS | Blocks | Blocks/s | Requests/block | Idle |
| --- | --- | --- | --- | --- | --- |
| a6448f7, before | 10 | 725 | 2.41 | 3.93 | 20% |
| a6448f7, before | 25 | 310 | 3.29 | 3.79 | 41% |
| c8ca032, after | 10 | 313 | 3.25 | 3.10 | 0% |
| a74cbdd, after | 25 | 409 | 8.17 | 2.86 | 0% |
| 853471f, after | 25 | 412 | 7.94 | 2.90 | 0% |

Before, every step read the head first (a quarter of all requests, and a
~280 ms round trip in each step), and a drain that stopped on its 32 steps or
8 s waited for the next 10 s tick. Now a drain stopped by its budget drains
again at once, and a step below the observed head reuses it for up to a
second. BSC's scanner polls every 3 s and starts no step after 3 s: at 10 s,
0.45 s blocks left 15-22 blocks between drains, past the 12-block count, so
every drain opened by storing a lag past the count for about a second, on the
same grid the payout and sweep lanes tick on. At 3 s a drain opens about 7
blocks behind; measured on a 0.45 s chain with 120 ms calls, that costs about
50 more head reads a minute (one request each) and about 23 more
`task_health` writes a minute, block reads unchanged. Each run keeps the
schedule's 8 s, so its first step (its head read, then the block, its receipts
and its trace) may take up to 8 s. A first step that takes longer is cut, the
run is recorded as failed with `task_health.last_error` beginning `no block
finished inside the live scanner's 8s run`, and every later run reads that
block again from the start, so the scanner stays on it until the node answers
faster: each of those calls must take well under 0.7 s on a block near the gas
limit (see the mainnet launch checklist, section 1), and on BSC the error says
so (`each well under 700ms to keep pace`). The cut also names the wait on the
checkpoint (`chain_sync_checkpoints.last_error = evm_node_slower_than_run`), so
`/readyz` lists the network under `money_lanes` with the run's budget and that
latency, and the network's payouts and sweeps wait for the scanner; the first
step that commits clears it. Per call, unlimited and
sequential:
`eth_getBlockByNumber`,
`eth_getBlockReceipts` and `debug_traceBlockByNumber` each take ~125-135 ms at
the median, decoding ~0.2 ms and the database commit ~5 ms per block. Both
runs are limiter-bound: 10 ÷ 3.10 = 3.2 blocks/s, 25 ÷ 2.86 = 8.7 blocks/s.
Rerun it against a candidate node with `FIATLESS_SCANRATE_URL` (see
`scanrate_live_test.go`; `FIATLESS_SCANRATE_PREFETCH` sets the depth, unset
keeps 8); CI never sets it.

### A scanner waiting on its node

`canonical-evm-live-<blockchain UUID>` fails every cycle, its
`task_health.last_error` starts with `evm_node_state_unavailable` and
`chain_sync_checkpoints.last_error` is `evm_node_state_unavailable`; `/readyz`
lists the chain under `money_lanes` as waiting on a node that cannot serve its
next block, and the `tasks` check goes degraded. The node answered the trace
of `next_position` with pruned state (`missing trie node`, `historical state
not available`, `state at block #N is pruned`, `Unknown state`, `Archive
requests require a personal token`). No block is skipped: the scanner retries
the same block every cycle and resumes by itself once a node serves it.

1. Confirm with a trace of the checkpoint's `next_position` against the
   configured node, and against the candidate node.
2. Point the network at a node that serves that block's state: `ETHEREUM_NODE_URL`
   or `BSC_NODE_URL` for a built-in network, the variable a dynamic node
   profile names in `rpc_url_env` for a dynamic one. Recreate the `api` as
   above, with `up -d --force-recreate api`; a `restart` or a plain `up -d` can
   keep the old node.
3. Keep that node. The next outage longer than a pruned node's window wedges
   the scanner again.

`evm_node_history_unavailable` is the same wait for a node past its receipt
retention: it answered `eth_getBlockReceipts` for a block with transactions
with no receipts (PublicNode's BSC answer for blocks about 12-24 h old), or
geth's `pruned history unavailable` (code 4444) for the block or its receipts.
Take the same steps with a node that keeps that block's receipts.

Do not re-provision the network at the head or move `next_position` by hand:
that skips every block in between, with the deposits in them. The history lane
reports the same condition for a wallet proof as
`history_evm_node_state_unavailable`.

`evm_node_slower_than_run` is the same wait for a node too slow to read the
next block inside the live scanner's 8 s run (see 5A): `task_health.last_error`
begins `no block finished inside the live scanner's 8s run`. The scanner asks
again every cycle and resumes by itself once the node answers in time; if it
lasts, take steps 2 and 3 with a node that answers a full block, its receipts
and its trace each well under 0.7 s (the mainnet launch checklist, section 1).

`evm_node_trace_refused` is the same wait for a trace the node refused without
saying the method is missing (see "A trace method" in 5A). The scanner asks
again every cycle and resumes by itself once the node answers. When
`task_health.last_error` says `kept until the node confirms block <N>`, the
network's own method stopped answering, and the scanner moves to the other
method by itself once the node confirms block N (see "One method per network"
in 5A). If it
lasts, confirm with both trace methods against `next_position`, then take
steps 2 and 3 with a node that answers one.

`evm_node_trace_failed` is a node that served the block and its receipts but
not its trace: see "A block its node cannot trace" below.

`evm_node_response_too_large` is the same wait for a node that answered the
block or its receipts with more than 256 MiB, counted after the transport
inflated a compressed answer: go-ethereum holds an answer whole, so the client
stops reading there. No block of a network below about 280M gas a block answers
that much, so the node or a proxy in front of it is likely broken: take steps 2
and 3 with another node. If a healthy node answers the same, the network's
blocks outgrow this release: `fiatless reanchor` (below) moves the scanner past
them once an archive proves that nothing of this deployment moved in them.

### A gap no node you can reach serves: `fiatless reanchor`

When no node you can point the network at serves the blocks the scanner waits
on, `fiatless reanchor` moves an EVM scanner (Ethereum, BSC or a dynamic
network, section 2A) waiting as `evm_node_state_unavailable`,
`evm_node_history_unavailable` or `evm_node_response_too_large` to a finalized
block, and skips the blocks between. It writes nothing unless an archive node
proves that nothing of this deployment moved in them:

- the archive answers with the same chain: the scanner's last block and the
  anchor have the hashes the database and the configured node give them;
- every tracked address (deposit wallets, main wallet, treasury binding) has
  the same native balance, nonce and balance of every listed ERC-20 token at
  the scanner's last block and at the anchor;
- `eth_getLogs` finds no listed token's `Transfer` from or to a tracked address
  over the gap, after it returned the newest token transfer this deployment
  recorded before the gap.

You need an archive endpoint for the network (state at any block through
EIP-1898 block hashes, `eth_getLogs` over the gap; https on mainnet) on another
host than the configured node: the same host under another scheme, port, path
or key is refused, so the proof never rests on the node that wedged. The
configured node must report a finalized block. Take the newest finalized block
as the anchor, so the configured node still keeps the next one:

```bash
fiatless reanchor -chain <blockchain UUID> -anchor <finalized block> \
  -archive https://<archive node> -log-span <the provider's eth_getLogs range> \
  -operator <you> -reason "<what wedged it, and why the gap may be skipped>"
```

Every local user can read a command's arguments in the process list, so an
archive URL that carries a provider key does not go in `-archive`: leave the
flag out and give the URL in `FIATLESS_ARCHIVE_URL`, or in a file in the api's
secrets directory named by `FIATLESS_ARCHIVE_URL_FILE`
(`docker compose --env-file /path/to/operator.env -f compose.yml run --rm --no-deps -e FIATLESS_ARCHIVE_URL_FILE=/run/secrets/fiatless_api/<file holding the archive URL> api reanchor ...`).
`evm-untraceable-pass` reads its `-archive` the same way.

The proof reads the archive one call at a time (at most 10 a second):
`addresses x 2 x (2 + tokens)` state reads and
`2 x ceil(gap / log-span) x ceil(addresses / 500)` log calls. A refusal names
what moved, or what the archive could not answer, and writes nothing; so does
a scanner that moved, halted, or a tracked address or token added while the
proof ran (run it again). On success one transaction stores the anchor block,
moves the checkpoint to the block after it, marks it stale and records
`audit_events` action `chain_sync_checkpoint.reanchor` with the proof. Payouts
and sweeps on the network wait until the scanner commits that block, at its
next cycle.

Do not use it when a node that serves the gap is within reach (the scanner then
reads every block; nothing is skipped), when the proof would cost more than
waiting for such a node, on a halted checkpoint (see
[halted-chain-recovery.md](halted-chain-recovery.md)), or for a scanner that is
only behind. If anything moved in the gap, the scanner must read it.

### A block its node cannot trace

`canonical-evm-live-<blockchain UUID>` fails and
`chain_sync_checkpoints.last_error` is `evm_node_trace_failed`: the node served
the scanner's next block and its receipts, then not its trace. Its tracer
answered `execution timeout` or `tracing failed`, the answer named one
transaction's trace as failed, the connection dropped, or the trace did not
finish inside the live scanner's 8 s run. `/readyz` lists the network under
`money_lanes`. Nothing is skipped: deposits on the network wait, and so do its
payouts and sweeps, on Ethereum, BSC and every dynamic network alike.

A first failed try is asked again at the next cycle, as a provider's passing
refusal would be. From the second in a row the scanner leaves the block's trace
alone for a pause, 1 minute doubling up to 15 minutes, then asks again:
`task_health.last_error` begins `the trace of the next block on network
eip155:<id> failed, and is asked again from <time>` (`at the next cycle` after
a first failure), or `... did not finish inside the live scanner's 8s run, and
is asked again ...`. The runs in between read the block and its receipts but
not its trace, keep the wait named, and record a heartbeat, not a failure: the
lane counts one failure per try (**LaneFailingEveryCycle** in
[lane-backlog-alerts.md](lane-backlog-alerts.md)), so a node the trace runs out
of memory goes down at the first two tries (once more if the scanner, behind
the head, had read the block ahead before any trace failed) and then once per
pause, not once per cycle. After a failed try the scanner traces no block ahead
of itself until a trace it asks for answers again: the blocks after an
untraceable one may hold the same transaction, and they are asked one at a
time, by the scanner's own step. From the third failed try in a row `/readyz`
answers `degraded` and names the lane under `tasks` (**ReplicaNotReady**),
until two clean cycles once the block is read: at the earliest about 70 s after
the first try at the default 10 s poll, later while another replica holds the
lane's runs. Each `api` replica keeps its own pause, so a deployment of several
asks once per replica. A node that answers ends the pause at the next try and
starts the count again; to ask at once, recreate the `api`.

The call tracer copies each call's input, which costs no gas: a transaction
that expands its memory once and then calls in a loop passing it makes a trace
of gigabytes that no node finishes (about 0.0017 ETH at the 2^24-gas limit for
one no node can trace, 0.0001 ETH for one past the 8 s run), and a node that
keeps trying may run out of memory each time.

1. Time the trace of `next_position` on the configured node and on another
   node, allowing it minutes:

   ```bash
   curl -s -o /dev/null --max-time 300 -w '%{time_total} s, %{size_download} bytes\n' \
     -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["<next_position in hex>",{"tracer":"callTracer"}]}' \
     https://<node>
   ```

   A node that answers in well under a second with a few MB is a node to point
   the network at, as in "A scanner waiting on its node". When every node fails
   or answers hundreds of MB, a transaction of the block cannot be traced.
2. Find it: the transactions of the block by gas used (`eth_getBlockReceipts`),
   then `debug_traceTransaction` with `callTracer` for the likeliest, with the
   same timeout. The one that fails, drops the connection or answers hundreds of
   MB is it. Ask a node you can afford to restart.
3. Pass it, on any EVM network (Ethereum, BSC or a dynamic one, section 2A),
   inside the deployment as `clear-halt` is run:

   ```bash
   fiatless evm-untraceable-pass -chain <blockchain UUID> [-blocks <n>] -tx <hash>[,<hash>] \
     -archive https://<archive node> -operator <you> -reason "<what you found>"
   ```

   It traces each other transaction of the block alone on the configured node
   (`debug_traceTransaction` with `callTracer`, or `trace_transaction` on a
   network read with `trace_block`) and refuses, naming it, unless each
   answers within a minute; then it traces each one named in `-tx` and refuses
   unless its trace fails inside the 8 s run. A refusal of the first kind on a
   node that is up names another transaction to add to `-tx`. Leave `-tx` out
   when every transaction traces alone and only the block's whole trace does
   not finish: the pass then carries them all. The scanner asks for the
   block's trace again at the end of each pause until the pass exists, and a
   try while the door runs may take its node down: start the door right after
   a try, so it has that try's whole pause (`task_health.last_error` names
   when the next one is), or run it against another node of the same client
   in a one-off container that reads that node's URL from a file in the api's
   secrets directory
   (`docker compose --env-file /path/to/operator.env -f compose.yml run --rm --no-deps -e BSC_NODE_URL= -e BSC_NODE_URL_FILE=/run/secrets/fiatless_api/<file holding the other node's URL> api evm-untraceable-pass ...`,
   or `ETHEREUM_NODE_URL`, or for a dynamic network the variable its node
   profile names in `rpc_url_env`, whose `_FILE` form is read only for a name
   ending in `_URL`, as the README's `BASE_EVM_RPC_URL`: mainnet refuses a
   node profile with another name, testnet warns at start; a setting and its
   `_FILE` both set is refused, and a URL on the command line shows its key in
   the process list), or stop the `api` while it runs and start it after.

   **A run of such blocks.** The same transaction can sit in several blocks in
   a row, about 0.0017 ETH each. Before the door, look at the blocks after
   `next_position` for more of them (the same sender or contract on an
   explorer, or step 2 on each), and pass the run at once: `-blocks <n>` passes
   the scanner's next block and the n-1 after it, at most 16, each proven as a
   single block is. Every other transaction of the run is traced alone first,
   then each one named in `-tx` from any block of the run; each block must
   follow the one before it on the configured node and have the same hash on
   the archive; `-uncredited` is the sum for the whole run. The scanner then
   reads every block of the run from its pass, asking none of their traces. A
   longer run is passed in parts, each once the scanner waits on its first
   block.

   The archive endpoint (another host than the configured node; https on
   mainnet) replays each untraced transaction with `debug_traceTransaction` and
   `prestateTracer` in diff mode, and the door names every tracked address
   whose balance it moved beyond the transaction's own value and fee. The
   scanner cannot credit such a payment, which only a call no node traces made.
   The door refuses, naming each address and amount, until you give their sum
   back with `-uncredited <wei>`. Then the deposit reconciliation raises a
   deposit wallet's share as **DepositGapsOpen** in
   [lane-backlog-alerts.md](lane-backlog-alerts.md), credited from the
   console; the treasury's or the main wallet's is counted with **Count** on
   Home.

On success one transaction stores the pass on the scanner's last block
(`chain_blocks.metadata.untraceable_pass`, and for a run the passes of the
blocks after it in `untraceable_run`) and records `audit_events` action
`chain_sync_checkpoint.pass_untraceable` with the blocks passed, the
transactions passed, what their own traces answered and what was left
uncredited. At its next cycle the scanner reads the block, or the run, from the
passes without tracing it, credits what every other transaction moved, and goes
on; payouts and sweeps resume once it has. While a pass sits within 16 blocks
behind the scanner, every replica, a restarted one too, traces no block ahead
of the scanner: the scanner traces each block after the passes itself, one at
a time, until one answers, so a run you did not pass costs its node one trace
at a time.
A refusal writes nothing, and neither does a scanner that moved, halted, or a
tracked address added while the door ran (run it again). A reorg that replaces
the block leaves the pass unused: the scanner then reads the new block.

### A scanner stopped on a transaction's chain ID

The checkpoint reads `scanner_stale` with `last_error = read_block_failed`, and
`task_health.last_error` names a transaction of `next_position`. The scanner
retries that block every cycle and skips nothing.

- `transaction chain ID <X> differs from configured <id>`: the transaction is
  signed for another chain, so the node answers for another network. Point the
  network at a node of the configured chain and recreate the `api` (`docker
  compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`; a
  `restart` or a plain `up -d` can keep the old node).
- `type <N> transaction <hash> reports no chain ID`, `legacy transaction <hash>
  reports no v`, or `type <N> transaction <hash> reports a malformed v <v>`: the
  provider drops or garbles a field the signature needs. Point the network at
  another node and recreate the `api` the same way.

A legacy transaction's chain ID is the one its `v` signs: an unprotected one
(`v` 27 or 28, keyless deployments among them) has none, whatever `chainId` the
provider writes on it. rpc.sepolia.ethpandaops.io writes `"chainId":"0x0"`
there, and before this release that stopped Sepolia at block 11867098 with
`transaction chain ID 0 differs from configured 11155111`. After upgrading the
scanner reads such a block at its next cycle; nothing needs doing.

### A lane failing with `out of shared memory`

A task's `task_health.last_error`, or any line of the api log, says `out of
shared memory (SQLSTATE 53200)` (the database server's own log adds a hint to
increase `max_locks_per_transaction`). PostgreSQL keeps every session's locks
in one shared table, sized at server start by `max_locks_per_transaction`
(default 64) times `max_connections` and the server's other processes: at the
defaults one transaction can hold about 14,900 before it fails. While the table
is full, every session that needs a lock fails, on every network; each lane
retries at its next run and nothing is half-written.

Fiatless keeps its own share small. A block or history write takes one naming
lock per asset it pays an address that did not request it, whatever the number
of addresses, and a confirmation, a rewind or the incident pass takes at most
1,000 wallet locks, then locks `unrequested_arrival_incidents` instead (every
network's incidents then wait for it to commit: about a second for a payment to
16,000 addresses on a test database, 2026-11-09). Before migration 112 a
payment to about 15,000 such addresses, or 7,500 while a confirmation of an
earlier one ran, filled the table. So find who holds the locks:

```sql
SELECT lock.pid, count(*) AS locks, session.usename, session.state,
       now() - session.xact_start AS open_for, left(session.query, 80) AS query
  FROM pg_locks AS lock
  JOIN pg_stat_activity AS session ON session.pid = lock.pid
 GROUP BY lock.pid, session.usename, session.state, session.xact_start, session.query
 ORDER BY locks DESC
 LIMIT 10;
```

End a session that should not be there with `SELECT pg_cancel_backend(<pid>)`.
If the holders are the deployment's own lanes, raise `max_locks_per_transaction`
(256 holds four times as many) and restart the database server; on a managed
service set it in the parameter group. A standby needs the same or a higher
value than its primary, or it refuses queries.

### A block slower to write than to read

`canonical-evm-live-<blockchain UUID>` fails and its `task_health.last_error`
starts `network eip155:<id> (see docs/runbooks/canonical-evm-runtime-provisioning.md
section 5A, "A block slower to write than to read")` and names `block <N> was
read, but its write did not finish inside the scanner's 15s lease (database load
or lock waits, not the node)`. The node is not at fault: the block was read
inside the run. Its write is one database transaction, which may outlast the
run's 8 s: the scanner renews its lease for the write and gives it the lease,
15 s, or 1 ms for each transaction, event and effect the block holds when that
is longer, less the 2 s it keeps to hand the lease back. So the densest block a
network's gas limit allows commits on any network, one added from the console
included: a block of 80,000 transfers to tracked addresses got a 162 s lease and
committed in 17-20 s on a loaded test host (2026-11-16), where the 15 s lease
cut it on every run before. The error names the lease that block got and the
one the next run gets. A write cut there rolls back whole; the next run reads
the block and writes it again under twice the lease, and nothing is skipped or
half-written. The same applies to every family's scanner with its own lease
(Tron: 90 s), and to a rewind that takes back a payment posted in thousands of
transfers. A rewind's lease counts 1 ms for each event it orphans and each of
their effects, and 15 ms for each transaction it takes back: each one runs 7 to
12 statements of its own, so a database about a millisecond away is covered.
Its error says `the rewind to block <N> did not finish inside the scanner's
<lease> lease`, it is never a halt, and the next run rewinds again under the
lease the error names. On a test database 0.5 ms away (2026-11-19), 2,000
transfers to a customer took back in 18 s inside their 42 s lease, where the
15 s lease counted by events alone cut them on every run, and at 2 ms a
statement 1,000 were cut once under their 22 s lease and rewound in 38 s under
the next, 44 s.
Each write or rewind in a row cut there doubles the next lease, up to 30
minutes; one that commits returns the scanner to its sized lease. So a
database farther away, short of CPU or held by a lock passes the block or the
reorg after a few runs, while deposits wait and payouts and sweeps stay fenced
(`last_error` reads `reorg_projection_pending`). A cut at 30 minutes repeats:
find what holds the database with the `pg_locks` query above and end it, or
give the database the CPU or the network distance the lane needs. Each
replica doubles its own lease, so with several replicas the lane gets there
after a few more cuts. A replica that dies mid-write holds the lane until the
lease it renewed runs out.

A block's events, effects and observations go in a few statements whatever
their number, so even a block an outsider fills with dust to an address we
track writes inside that. On a heavily loaded test database (2026-10-28), one
transaction paying the treasury 9000 times wrote in 3-5 s and 20000 times
(about what a 70M-gas BSC block can hold) in 7-11 s; moved by a reorg to
another block at the same log indexes, they wrote again in 4.5 and 5.5 s. A
reorg that puts the transaction after another one shifts every log index, and
an ERC-20 event's key carries its log index. Alike transfers (the treasury's
9000) still keep their events. In a multi-send to many addresses each key then
names another transfer: the old events are retired, keeping their reversed
postings, and the new ones are written with the rest in the same few
statements. On 2026-11-09, at a load of about 50, 9000 transfers to different
addresses re-included that way wrote in 11 s, inside the lease, against 5 s at
unchanged indexes. A full block of ordinary traffic with 600 deposits wrote in
under a second. A write that still runs out is waiting for the database:

1. Look for a transaction holding rows the write needs (an open `psql`
   session, a migration, a stuck job):

   ```sql
   SELECT pid, state, wait_event_type, wait_event, now() - xact_start AS open_for,
          left(query, 120) AS query
     FROM pg_stat_activity
    WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
    ORDER BY xact_start;
   ```

   End the one that should not be there with `SELECT pg_cancel_backend(<pid>)`,
   then `pg_terminate_backend(<pid>)` if it stays.
2. Otherwise the database is overloaded (CPU or I/O); relieve it. The scanner
   resumes by itself at its next cycle once a write fits.

Do not re-provision the network or move `next_position`: that skips the block
and every deposit in it. If neither applies and the error persists, keep the
block number from the error for the engineers.

### A confirmation slower to write than its run

`canonical-evm-confirmation-<blockchain UUID>` (or another family's
confirmation task) fails and its `task_health.last_error` names a chain
transaction and says `confirmation write outlasted its lease: it was claimed,
but its write did not finish inside the run and the 15s lease after it
(database load or lock waits, not the node)`. Confirming one transaction (its
postings, the customers its event names, its incidents) is one database
transaction, which may outlast the run (4 s on EVM) by 15 s. A write cut there
rolls back whole: nothing is posted twice or half-posted. The transactions
behind it do not wait for it. The lane confirms them first and writes the cut
one again whenever none of them is left, and at the latest after a minute,
then 2, 4, 8 and at most 16 while its writes keep running out; the error says
from when. Each cut doubles the lease of its next write, up to the 3 minutes
the scanner waits to fence a reorg (the write holds the checkpoint shared),
and the error names it (`written again under a 30s lease`), so a database
slower than the lease passes it after a few cuts. It is never dropped. One that is
cut on every run fails the task each time nothing younger is waiting, which
pages **LaneFailingEveryCycle**, and `task_health.last_error` names it.

A payment split into thousands of transfers posts in a few statements. On a
loaded test database (2026-11-04), 9000 transfers to one customer confirmed in
about 3 s, 3000 transfers each to a different customer in about 1.5 s, 9000 to
the treasury with its funding gate open in about 3 s, and 9000 of a token the
address did not ask for (one incident) in under a second. An outsider's payment
of 1 unit to the counted treasury beside 5000 transfers between its own
addresses, on a network with 5000 customer addresses, confirmed with the
deposit behind it in under a second (2026-11-09). A confirmation reads only its
own payment, never what arrived earlier at the same addresses: after 100,000
earlier payments of 1 wei to one address, the next one and a deposit behind it
confirmed in one 1.4 s run, on statistics older than all of them (2026-11-11).
One transaction of 80,000 transfers confirmed in 16-19 s, and one of 120,000
was cut on every run (2026-11-16, a loaded test host): only a network with no
per-transaction gas cap fits that many in one transaction (Ethereum and Base
cap one at 2^24 gas, about 4,800 transfers). A write that still runs out at
its grown lease is waiting for the database: follow steps 1 and 2 above.
No setting raises the lease.

Statistics older than such a payment can also plan its confirmation badly. In
a test whose statistics predated the payment, re-confirming 4000 transfers to
2000 customers after a reorg took 30-35 s, every run cut; after `ANALYZE;` it
took 8 s, inside the lease. Autovacuum takes statistics within minutes; running
`ANALYZE;` yourself lets the next run fit.

With nothing to confirm, the lane reads its late work: what a write after
confirmation gave a transaction to post (a sweep link, a naming, a late event,
a treasury gate, a posting at another address of ours) or to announce (a
payout that settled or was linked after its transaction confirmed, whose
`transaction.confirmed` waited for that). It also gets a turn ahead of the
transactions still confirming once a second, for about half a second of
reading, and opens a treasury gate that is due once its reading reaches the
end of the queue (a long queue takes a few turns): each scanner step makes
every confirming transaction due again, so a stream of them (an outsider's
dust to a customer address, a busy merchant) would otherwise never leave the
lane with nothing to confirm. Behind 3,000 confirming transactions and head
readings every 450 ms, a late credit posted within a second and a gate opened
within a second (2026-11-19), where before neither did in 60 s behind 400.
Each such write queues its
transaction in `late_work_transactions`, and the lane reads only that queue,
oldest first, in chunks sized to take about half a second; the network's
history, its payouts included, is never read. Each chunk reads at most 2,048
queued rows after where the last one stopped, so transactions still confirming
in the queue are passed over a window at a time, and the next run resumes the
walk; at the queue's end it starts again from the oldest. Behind 1,000,000
confirming transactions a walk took five 4 s runs on a test host
(2026-11-12). A chunk read for longer
than 2 s is halved and read again in the same run, down to one transaction; a
chunk started inside the run finishes under the same lease, and the rest
waits for the next run. Only a single transaction whose read outlasts the
lease names `read the late work queue` in `last_error`: the same database
waits as above.
On a lane that is caught up the queue empties within a few runs; rows older
than that mean the reads do not fit:

```sql
SELECT blockchain_id, count(*), min(queued_at) FROM late_work_transactions GROUP BY blockchain_id;
```

A payout whose transaction confirmed and that settled, yet whose transaction
never got the `transaction.confirmed` the merchant docs promise (every EVM
payout's; on other networks one paying a customer address, or one a reorg
reported reverted), was not queued.
Queue every such transaction again: as `fiatless_schema_owner`, run the
statement that follows `-- What the late payout claim could still announce` in
migration 141 (`141_a_payouts_announcement_waits_in_the_late_work_queue.up.sql`).
The lane's next idle run announces them; run again, it changes nothing.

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
- every intended active dynamic row is admitted on its own against strict
  schema v1; malformed metadata, an unresolved environment reference, an
  identity collision, a signer failure, or a node that fails its probe leaves
  only that row's network out, `/readyz` names it, and every other network is
  admitted;
- a row whose environment is not root `MODE`, a reserved built-in chain ID,
  native decimals other than `18`, or a node probe beyond the configured
  admission deadline leaves that row out; a dynamic row count above the
  configured cap leaves every dynamic row out, and the built-in networks still
  start;
- dynamic node and indexer connections reject mixed public/private DNS answers,
  environment-proxy routing, redirects, and WS/WSS node URLs; an allow-private
  test fixture proves the explicit exception without weakening those controls;
- each built-in proves its node chain ID before signer binding or wallet writes;
  its restricted transport rejects non-HTTP(S) schemes, URL userinfo,
  fragments, environment proxies, and redirects; a deployment-owned
  private/loopback fixture remains reachable, path/query provider secrets are
  absent from surfaced errors, and testnet uses the exact `ethereum-env` or
  `bsc-env` profile with coin type `60`;
- each dynamic network's testnet signer binding is written in its own
  transaction, only after that network passes node and signer preflight; exact
  replay is idempotent, wallet/profile/path drift or a future activation leaves
  that network out, and concurrent replicas converge under deterministic
  advisory locks/database time;
- the testnet Back Office sends references only; exact and concurrent replay is
  idempotent, conflict is visible, late failure rolls back all four catalog
  rows, and success returns `202 pending_restart` rather than claiming live use;
- a missing/mismatched identity, policy, allowlist, node chain ID, required
  tag, terminal verifier, or stream set leaves that network out;
- a network that fails provisioning writes no checkpoint or block, and the
  other networks are provisioned without it;
- successful provisioning creates exactly one checkpoint per network;
- observed-only networks anchor at
  `max(0, observed_head - max_reorg_depth)`;
- tagged networks anchor at `finalized`, otherwise `safe`;
- every checkpoint has `next_position = H + 1`, exact `last_block_hash`, the
  approved revision, non-stale health, and no halt;
- only after readiness are tasks, activation, and existing-wallet enrollment
  exposed;
- the task names are exactly the canonical names this runbook lists and
  contain no `EVMBlocks`, `WalletSync`, or `legacy` name;
- outbound disabled proves the ingestion plan alone; outbound enabled adds
  exactly one global
  `canonical-evm-withdrawal-broadcast`,
  `canonical-evm-withdrawal-settlement`,
  `canonical-evm-withdrawal-recovery`, and
  `canonical-evm-withdrawal-reconciliation` task;
- an enabled chain's empty result or plan mismatch leaves that chain out while
  the others schedule; a task-provider panic, an invalid task, or a duplicate
  name produces zero scheduled tasks;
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
wallet and rerun rather than bulk-updating statuses. A wallet created before a
token admission is walked at the scanner's revision, and its job's asset rows
keep the older revision the wallet pinned.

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

Do not proceed until every field this runbook asks you to record is filled and
approved.
During the controlled window:

1. deploy the reviewed manifest with exact `MODE=mainnet`,
   `EVM_CANONICAL_ENABLED=true`, `EVM_CANONICAL_TERMINAL_VERIFIER=node_state`,
   the reviewed `EVM_SWEEP_ENABLED` and `EVM_OUTBOUND_ENABLED`, each built-in
   network's approved depth (section 4), all shared canonical values, and the
   complete intended built-in/dynamic network set, including the three
   deployment-owned dynamic catalogs;
2. stop the previous deployment so no legacy or duplicate EVM task can run;
3. take the approved backup and record restoration evidence;
4. apply migrations with checksums and inspect the runtime-identity and
   allowlist-revision objects for zero
   implicit binding rows;
5. insert the exact signer binding for every EVM network (section 2A; for the
   pilot's Ethereum and BSC, `fiatless bind-treasury` as
   [mainnet-launch-checklist.md](mainnet-launch-checklist.md) section 4 runs it,
   after the first start has written a fresh database's network catalog), and for a
   dynamic network its runtime identity and policy/head too (sections 2 and
   4), using reviewed transactions; a built-in network's identity, native
   asset, allowlist revision and policy come from its first start at its
   approved depth; never rely on testnet auto-seed or a testnet
   `202 pending_restart` result;
6. verify each binding row and any existing wallet namespace exactly match
   the configured profile, `bip44` coin type, derived index-0 address/path;
7. verify each allowlisted asset has the approved active lifecycle state and
   deposit/withdraw/sweep flags before enabling its external operation;
8. re-run identity, allowlist, policy, node, tag, terminal-coverage, dynamic
   metadata/signer-reference, and SSRF checks;
9. start the process: it provisions every network that passes and leaves out
   any that does not, naming it in `/readyz`;
10. require `/readyz` to answer `ready`, with no chain or network named in its
    `chains` check and none its `money_lanes` check names as `sweeping
    nothing`, before accepting wallet activation;
11. verify every network's checkpoint and the exact task names this runbook
    lists;
12. drain existing-wallet enrollment to `remaining=0`;
13. enable external traffic only after health/lag/history/conflict alerts are
    receiving data and the approved soak/canary gate passes.

If any check fails, or `/readyz` names a network it left out, keep external
activation disabled. The process keeps running every other network; that is
containment, not an activation. Fix the external or configuration cause and
recreate the `api` with `docker compose --env-file /path/to/operator.env -f
compose.yml up -d --force-recreate api` (a `restart` or a plain `up -d` can
keep the old value). Do not drop the failed network from the manifest to turn
`/readyz` green.

## Signed legs recover from chain evidence

With outbound or sweeping on, a signed payout or sweep leg that may have
reached the network is recovered only from the exact bytes persisted when it
was signed; nothing rebuilds or re-signs it. The reconciliation tasks,
`canonical-evm-withdrawal-reconciliation` for payouts and
`canonical-evm-sweep-reconciliation` for sweep legs, handle four cases:

- **Exact adoption, escalated cases included.** When the scanner records a
  leg's exact signed hash, in any state but `reverted`, the leg returns to
  `broadcast` and settles as usual, even if its case already waits in
  `operator_attention` or, for a payout, an operator closed it with
  `fiatless resolve-case`; an escalated payout case then closes with a worker
  audit row, and a closed one stays as the operator left it. A case escalated
  because its persisted evidence is invalid stays with the operator.
- **Byte-exact resend of an evicted leg.** A `broadcast` leg the scanner has
  not recorded after the retry delay is looked up on the node, and so is a
  `confirming` payout whose transaction a reorg reverted. If the node lost it,
  its nonce is still unconsumed at the scanner's latest block, read by that
  block's hash on a healthy checkpoint, and its max fee per gas covers the
  head's base fee, the persisted bytes are sent again unchanged. No attempt is
  spent, nothing changes state, and the hold stays. A
  leg the node reports mined is left to the scanner. The same resend covers a
  leg or payout whose reconciliation case escalated on any code but invalid
  evidence, and a payout whose case an operator closed: it is never flagged,
  and its landing is adopted as above.
- **Back-pressure spends no attempt.** Bytes whose max fee per gas is below
  the head's base fee are not sent again. A reconciliation that finds them so
  sends nothing and gets its claim back: it retries under
  `reconciliation_max_fee_below_base_fee` with its attempt count unchanged, so
  the case never escalates however long the spike lasts, and the first claim
  after the base fee is back within its cap sends the exact bytes. A node that
  does not answer is treated the same way: a failed transaction, nonce or head
  read retries under `reconciliation_lookup_failed` or
  `reconciliation_nonce_lookup_failed`, and for a sweep leg a failed chain-id
  read does too, as does a nonce read that fails just before its resend
  (`reconciliation_pre_send_failed`). Neither lane claims a case while the
  network's checkpoint is unhealthy. A node that answers and refuses the bytes
  still spends an attempt per resend. A `broadcast` leg whose fee is below the
  base fee, whether or not the node still holds it, is flagged
  `max_fee_below_base_fee`; if the node lost it, the resend above sends it once
  the base fee is back within its cap.
- **Consumed nonce.** An evicted `broadcast` leg whose nonce another
  transaction consumed by the scanner's latest block is flagged
  `nonce_consumed_elsewhere`. For that leg, one in reconciliation, or a payout
  whose block a reorg took after settlement linked it, the task
  then reads the sending account's nonce at the block the chain's confirmation
  policy calls confirmed, by that block's hash on a healthy checkpoint, where a
  full node keeps state. When the nonce there is past the leg's and the leg's
  own hash is not on chain, the node's answer is kept in
  `evm_nonce_consumption_proofs`, which admits a row only at a canonical block
  the chain has confirmed and never changes one. A payout's proof names the
  deepest reorg the scanner follows (`EVM_MAX_REORG_DEPTH`) and counts only
  once its block has sunk below that depth while still canonical; until then
  the payout is not read again, and a rewind that orphans the block lets the
  task read a fresh proof. Our key signed something the gateway did not send:
  treat it as an incident.
- **Treasury nonce.** Before a payout is claimed the lane reads the treasury's
  pending nonce. One above the gateway's next nonce (0 before the network's
  first payout) is a transaction the gateway did not sign, or a wrong answer:
  the lane reads the treasury's nonce at the newest block below that depth on
  every cycle and adopts an answer equal to it at once; on a node without that
  state it reads at the confirmed block, keeps an answer that reaches it as a
  proof, and adopts the nonce only once that block has sunk below that depth
  while still canonical; before either adoption it also reads the nonce at the
  confirmed block. Until then, while the node cannot answer at the confirmed
  block, and while an answer above the pending count there or at a kept
  answer's block shows that count stale, the network's payouts wait unclaimed
  under `treasury_nonce_drift`, their `waiting_reason` too, spending no attempt.
  With a count at or below the next nonce, a payout is signed at that next
  nonce after one read at the confirmed block: an answer there above it holds
  the payouts the same way, and a failed read does not, warned once per outage
  (**TreasuryNonceDrift** in `lane-backlog-alerts.md`, which also names the two
  stale cases that still sign at a taken nonce, and what the read costs). A
  payout already signed above a nonce nothing fills has an audited exit,
  `fiatless fill-nonce-gap` (see **PayoutNotOnChain** there).

A flag is an attention case beside the leg: an `outbound_reconciliation_cases`
row for a payout, shown on the console Reconciliation page, or an
`evm_sweep_reconciliation_cases` row of generation 2 (fee) or 3 (nonce) for a
sweep leg. A flag moves no money: the holds and the address's nonce lane stay
held, settlement never waits on it, and it closes itself when the exact bytes
land. `fiatless resolve-case` closes a payout's case after review but releases
nothing: the lane keeps resending the payout's bytes while its nonce is
unconsumed and settles it when they land. A nonce proven consumed means the
leg's own bytes can never land, and that proof is what releases it:

- **A sweep leg is released by the task itself**, in the transaction that
  records its proof: the leg parks as `nonce_consumed_elsewhere`, its nonce
  allocation becomes `replaced`, every open case beside it resolves under that
  code, its item is skipped and its fee hold goes back to the project. The
  address is free again, and the next session plans it from its recorded
  balances. The release waits while a reconciliation of the leg is running,
  while a send of its bytes is in flight, and until every other leg of its plan
  has settled. There is no operator door for a sweep case; off mainnet, the
  console's Reconciliation page lists the ones waiting for a person, read-only.
- **A payout is failed only by a person**, through the audited door
  `POST /api/v1/admin/withdrawals/{id}/fail-consumed-nonce` (`admin:chains`,
  mounted on mainnet too), which the console's Reconciliation page calls beside
  the payout's case. It acts only on a decision the console recorded in the
  last five minutes: an `admin_console.withdrawals.fail_consumed_nonce` audit
  row by an admin user, naming this payout, the reason and the person's
  attestation that the transaction that took the nonce is not this payout. In
  one transaction it marks the allocation `replaced`, fails the payout with
  `nonce_consumed_elsewhere` (not retryable, announced as `withdrawal.failed`),
  releases both of its holds, cancels every open case and ends the payout's
  reorg case, lifting that case's account freeze, audited as
  `withdrawal.failed_on_consumed_nonce`. It answers `409` without a proof that
  still stands (canonical, below the reorg depth it names, the payout's own
  hash not on chain), while
  a reconciliation of the payout is running, and for a payout no longer waiting
  on its signed nonce. A payout whose block a reorg took after settlement linked
  it (`confirming` with an open reorg case) still waits on its nonce.

The alerts that page on these cases are in
[`lane-backlog-alerts.md`](lane-backlog-alerts.md).

## OP-stack networks

**How a network is known to be OP-stack.** At every start the runtime asks each
network's node for the code at the GasPriceOracle predeploy,
`0x420000000000000000000000000000000000000F`, at `latest`. Every OP-stack chain
(Base, Optimism and the rest) has it from genesis. Code there makes the network
OP-stack; no code makes it an ordinary EVM network; a node that does not answer
leaves the network out, as a failed chain-id check does. There is no setting to
override the answer.

**What is recorded.** On an OP-stack network the sender pays gasUsed ×
effectiveGasPrice, the receipt's `l1Fee` and, since Isthmus, an operator fee.
Receipts are read as raw JSON so these fields survive, and the recorded fee
(the fee effect, `chain_transactions.fee`, a payout's `network_fee` posting) is
their sum. A deposit transaction (type `0x7e`) pays none. A receipt that
reports `l1Fee` has it added on any network. These receipts stop the network's
scanner at their block instead of being guessed at: it retries the block every
tick, its checkpoint reads `scanner_stale` with `last_error =
read_block_failed`, and the log line names the cause:

- `OP-stack receipt reports no l1Fee`: the provider strips the field. Point the
  network at an op-geth node, or a provider that passes the field through; the
  next tick reads the block.
- `receipt reports only half of the operator fee parameters`: the provider
  mangles receipts. Point the network at another node, as above.
- `receipt charges an operator fee scalar, which is not modelled`: the chain
  turned on a scaled operator fee, whose formula differs between Isthmus and
  Jovian. This version cannot record it; keep the network out.

**What is held.** Every payout and sweep leg on an OP-stack network also holds
the L1 data and operator fee, inside its maximum fee: the GasPriceOracle's
`getL1Fee` for the widest transaction the network's policy can sign, plus
`getOperatorFee` at its `maximum_gas_limit`, times its `base_fee_headroom_bps`.
A payout prices it at `latest` before it is claimed, so an oracle that does not
answer spends no attempt, and a network whose L1 fee alone reaches
`maximum_total_fee_atomic` claims nothing: its payouts wait queued until the
L1 fee falls or the ceiling is raised, and the withdrawal task's error names
the network each tick. A payout whose gas and L1 fee pass the ceiling only
together is found after its claim, when its gas is estimated: it is requeued as
`rpc_estimate_failed` with that attempt refunded, as it is for an L2 fee spike
past the ceiling or a node that does not answer, and waits queued until the fee
falls or the ceiling is raised. Only an answer about the transfer itself spends
the attempt: a node that refuses to run it, or gas past `maximum_gas_limit`
(`rpc_estimate_refused`). A sweep leg prices it at the block its plan observed
and records it as `rollup_fee_atomic`; a gas top-up carries the token leg's L1
fee to the deposit address with its gas. Gas and L1 fee together stay within
`maximum_total_fee_atomic`, the figure the treasury gate and "Ready to pay out"
already reserve.

**When the chain charges more.** The L1 fee follows L1 after signing, so no
hold can bound it. A payout or sweep leg charged past its hold still settles, at
the fee the chain charged, and raises a treasury incident of kind
`fee_hold_overrun`: the excess, negative, on the transaction that took the
charges past the hold, at the wallet that sent it. A two-leg sweep shares one
hold, so its token leg names an excess its top-up began. The schema
admits a charge past a hold only beside that incident. A settled sweep leg a
reorg took and another block re-included is charged that block's fee: its reorg
case records the fee beside the leg's settlement and raises the same incident
for a re-included fee past the hold, unless the first inclusion's incident
already names that transaction's overrun. It shows on Home with the
other incidents; acknowledge it once reviewed. Overruns that recur mean the
headroom is too thin: raise the network's `base_fee_headroom_bps`. The excess
comes off the project's native balance, so a payout in reconciliation whose
bytes no node was ever given can find it short of its holds: it waits on
`project_insolvent` and parks after 30 minutes (see
[`lane-backlog-alerts.md`](lane-backlog-alerts.md),
**OutboundReconciliationNotResolving**). A settlement
refused as `a fee past its hold was paid by no wallet of ours` means the paying
address has no `wallets` row; the treasury's is its index-0 row.

**Reconcile an OP-stack network that sent before this version.** Fees recorded
earlier left out every `l1Fee`, so the treasury's ledger, and the native ledger
of every project that paid out there, sit above the chain by those L1 fees.
Recorded fees are canonical evidence and are not rewritten. After the deploy:

1. List the sends of ours the old version recorded:

   ```sql
   SELECT spent.tx_hash, spent.fee
     FROM chain_transactions AS spent
     JOIN wallet_meta AS meta ON meta.blockchain_id = spent.blockchain_id
     JOIN wallets AS ours
       ON ours.meta_id = meta.id AND lower(ours.address) = lower(spent.sender_address)
    WHERE spent.blockchain_id = '<network id>'
      AND spent.state = 'confirmed'
      AND spent.confirmed_at < '<deploy time>'
    ORDER BY spent.confirmed_at;
   ```

2. Read each receipt from an OP-stack node (`eth_getTransactionReceipt`) and sum
   its `l1Fee`, plus `operatorFeeConstant` where the receipt carries one. A
   payout's share falls on the project account its `network_fee` posting
   debited.
3. On Home the treasury's gap reads negative by the sum over sends from the
   treasury address; the rest sits on deposit addresses, whose gaps are
   display-only. A Count cannot credit a ledger above the chain, and this
   version has no debit door, so keep the figure and the transaction list in
   the operations log and leave the gap showing. A gap that keeps growing after
   the deploy is not this: find its cause.

Every transaction the old version recorded there, deposits included, keeps its
fee without the L1 fee, and the fee is part of what the writer compares when it
reads a transaction again. A reorg that re-includes such a transaction in
another block is not a conflict: the transaction takes that block's fee, the
L1 fee included. This version still refuses it as conflicting content when it
meets it again unchanged: a reorg that brings back the very block the old
version read halts the scanner with `canonical_content_conflict`, and a history
walk (a resumed job, or a new wallet whose history includes a transaction
already recorded for another of our addresses) fails with
`history_canonical_content_conflict`. A reorg reaches only blocks within the
confirmation depth, so deploy when no transaction touching our addresses there
is younger than that depth, and do not resume there a history job that failed
before the deploy.

## Rollback and correction limitations

### Before commit

Use `ROLLBACK` for the current operator transaction. The testnet Back Office
catalog transaction and each built-in or dynamic network's signer-binding
transaction each roll their own partial rows back. A successfully committed
exact testnet signer binding may remain if later manager initialization or
canonical provisioning fails; restart revalidates it rather than replacing it.
A terminal-coverage or provisioning failure occurs before checkpoint
persistence or rolls the shared checkpoint transaction back; the networks that
did not fail are then provisioned again without the one that did.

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

A start whose identity differs from the row is refused at every start, before
the network's first composition and after it, naming the settings the secret
came from (`ETHEREUM_WALLET_MNEMONIC` and `ETHEREUM_WALLET_PASSPHRASE`, BSC's,
or a dynamic network's signer profile) and each field that differs, stored
against derived. When the row is the one you reviewed, the process was started
with another seed, passphrase or signer profile: restore the reviewed ones, as
the refusal says; that restores the secret rather than forcing a match. A seed
that is not a valid phrase is refused before anything is derived, naming its
setting: restore the reviewed seed and recreate the `api` (`docker compose
--env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`; a
`restart` or a plain `up -d` can keep the old value). A wallet namespace written
under another main address than the one derived is refused naming both
addresses. The steps above are for a row that is itself wrong.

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

Retain the approved, redacted artifacts this runbook asks for:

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
- the exact outbound environment manifest and policy JSON digest,
  per-network gas/fee approvals, native/ERC-20 estimation and fee-mode fixtures,
  and ambiguous reconciliation evidence;
- the exact task names of the composed plan, a `/readyz` answer that names no
  left-out chain or network, and existing-wallet `remaining=0` evidence;
- normal/race/integration/reorg/outage test results;
- alert screenshots or query evidence;
- approvers, UTC activation time, rollback owner, and change ticket.

Never retain credentials or private signing material in this evidence set.
