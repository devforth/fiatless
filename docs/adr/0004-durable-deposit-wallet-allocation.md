# ADR 0004: Durable deposit-wallet allocation

- Status: Accepted for v1 foundation; mainnet values require operator sign-off
- Date: 2026-07-12

## Context

`POST /api/v1/wallets` reserves a `deposit_wallets.id` and returns a queued
resource. Key derivation and legacy `wallets` persistence must happen after the
API transaction without losing commands, creating two addresses for one
command, or allowing two replicas to activate the same resource concurrently.

The required job columns and state constraints for `deposit_wallets` already
exist (migration 1), so this decision adds no new migration. Migration 8 owns
`deposit_wallets_wallet_id_key`, the uniqueness constraint that makes
allocation replica-safe: two replicas may race to lease the same row, but only
one can ever attach a given `wallet_id` to it.
`queued` represents both first delivery
and scheduled retry, `allocating` is the leased state, `active` is terminal
success, and `failed` is terminal/dead.

## Decision

Workers select one ready row with `FOR UPDATE SKIP LOCKED`. Claims are limited
to the allocator registry's runtime-enabled blockchain UUIDs. A chain disabled
on restart therefore pauses its queued or expired jobs; absence from the current
runtime must never permanently fail an existing customer resource.

Every claim records a unique worker owner, acquisition time, expiry, attempt
number, and last-attempt time. A heartbeat extends only an unexpired lease owned
by the same worker and attempt. Expired leases are reclaimable. An expired lease
at the attempt limit transitions directly to terminal failure without executing
an extra chain operation.

The deposit command UUID is reused as the legacy `wallets.id`.
`CreateWalletWithID(ctx, depositWalletID)` first recovers an existing row by ID,
verifies that it belongs to the manager's `wallet_meta`, re-derives its index,
and verifies both address and derivation path. Only when the ID is absent does
it allocate the next index. This makes a crash after wallet insertion and before
deposit-resource attachment recoverable without a second address.

Every process may initialize the same manager concurrently. PostgreSQL enforces
one `wallet_meta` for `(blockchain_id, main_wallet)`, one address per metadata
namespace, and a non-null atomic `last_index`. `EnsureInit` uses deterministic
candidate IDs and reloads the winning rows after a uniqueness race. Main-wallet
creation and address lookup are scoped by metadata, so identical HD addresses
on Ethereum, BSC, or dynamic EVM networks cannot alias their index namespaces.
The migration refuses ambiguous pre-existing duplicate custody rows and
requires operator reconciliation instead of silently merging them.

The allocator registry carries each manager's actual address capability.
Requested and actual types must match exactly. In particular, a Bitcoin process
configured for one of `p2pkh`, `p2sh`, `bech32`, or `p2tr` does not silently
serve another requested scheme. XRPL v1 uses one derived account per deposit
wallet and does not invent a routing tag.

Before activation, the same database transaction revalidates every immutable
`deposit_wallet_requested_assets` row against current
`chain_asset_states`: blockchain, active state, deposit capability, and pinned
allowlist revision must still match. Matching state rows are held with
`FOR SHARE` until activation commits, preventing a concurrent quarantine or
revision update from slipping between validation and the active transition.
Native assets, EVM ERC-20 and Tron TRC-20
can share the derived account address. Solana SPL/Token-2022 and XRPL-issued
assets require durable ATA/trustline provisioning that is not implemented yet;
these requests fail closed with `asset_account_activation_required` and can
never be advertised as active. TRC-10 and migration-only legacy standards are
also outside this activation path.

Claim, retry, activation, and terminal-failure status transitions emit outbox
events in the same PostgreSQL transaction. Event identities include the attempt
for repeatable transitions and a stable terminal key for activation/failure.
Arbitrary adapter/RPC error strings are not persisted in public failure fields
or durable `last_error`; only bounded safe codes and messages are stored.

Deterministic retry delay is `base * 2^(attempt-1)`, capped at the configured
maximum. Process-local scheduler singleton mode reduces local overlap but does
not replace PostgreSQL leases, which remain authoritative across replicas.
All lease eligibility, fencing, retry scheduling and transition timestamps come
from PostgreSQL `clock_timestamp()`; replica wall-clock skew cannot steal or
strand work.

The requested allowlist revision is immutable and is never silently migrated.
A mismatch schedules bounded retries under
`requested_asset_revision_changed` because an operator may restore the pinned
revision while investigating a rollout. If it is not restored within the
command's attempt budget, the wallet becomes terminally failed. Explicitly
migrating a command to a newer revision requires a separate audited workflow.

## Configuration

| Environment variable | Safe default | Meaning |
| --- | ---: | --- |
| `DEPOSIT_WALLET_WORKER_ENABLED` | `true` | Runs the allocator task in this process. When false, this replica advertises effective public deposit capability as false; split API/worker deployments require the future durable worker-heartbeat protocol before they may admit commands. |
| `DEPOSIT_WALLET_WORKER_ID` | hostname + startup UUID | Lease owner; set explicitly only when replica IDs are unique. |
| `DEPOSIT_WALLET_LEASE_DURATION` | `45s` | Claim duration. |
| `DEPOSIT_WALLET_HEARTBEAT_PERIOD` | `15s` | Lease extension cadence; must be shorter than the lease. |
| `DEPOSIT_WALLET_POLL_PERIOD` | `1s` | Process-local queue polling cadence. |
| `DEPOSIT_WALLET_RETRY_BASE_DELAY` | `5s` | First deterministic retry delay. |
| `DEPOSIT_WALLET_RETRY_MAX_DELAY` | `5m` | Retry-delay cap. |
| `DEPOSIT_WALLET_ATTEMPT_TIMEOUT` | `10m` | Scheduler context deadline for one attempt. |

Before mainnet, operators must record approved values, expected allocator
latency percentiles, replica count, database connection-pool capacity, alerting
for expired leases/terminal failures, and the runbook for disabling a chain
without discarding queued work.

## Consequences and remaining work

- Deposit-wallet job leasing and wallet-manager index allocation are durable
  and replica-safe. Reserved-ID creation is externally idempotent across the
  wallet-insert crash window.
- Runtime startup fails when enabled blockchain IDs and allocator registry IDs
  differ, including dynamic EVM networks.
- Public deposit admission also requires a provisioned chain workflow publisher
  and an executable allocator task in the API process. API-only replicas fail
  closed until durable, fenced worker-coverage heartbeats are implemented.
- Disabling a network intentionally pauses its work; operators must monitor the
  resulting queue age.
- A crash after incrementing `last_index` but before inserting the reserved
  wallet leaves a harmless gap. A retry may use a later index; no duplicate or
  previously exposed address is created. Eliminating gaps would require an
  atomic command-to-index reservation table in a later migration.
- SPL/Token-2022 ATA creation and XRPL TrustSet/routing strategy need separate
  leased activation workers before those token wallet requests can succeed.
- The historical-indexer backfill job should be enqueued after activation in a
  subsequent slice; `history_sync_status` remains `pending` here.
