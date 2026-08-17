# ADR 0006: EVM outbound execution and reconciliation

- Status: Accepted as the v1 EVM outbound money-safety contract; mainnet remains blocked until the annex and every open production gate are complete
- Date: 2026-07-18
- Related: [ADR 0002](0002-confirmation-policy-and-progress.md), [ADR 0003](0003-chain-neutral-external-api.md), [ADR 0005](0005-canonical-evm-runtime-admission-and-handoff.md), [ADR 0007](0007-durable-evm-sweeping.md)
- Operations: [Canonical EVM runtime provisioning runbook](../runbooks/canonical-evm-runtime-provisioning.md)

> **The migration numbers in this ADR are pre-v1 and no longer resolve.** G0
> replaced the audited stream with a compact baseline, so nothing in
> `application/backend/migrations` carries these numbers any more. They are kept
> rather than renumbered because this record describes what was decided against
> the schema of its day, and rewriting the numbers would falsify that. Read them
> as history; for the current schema, read the baseline itself. The in-tree pin
> guard enforces only in-range references, so it does not and cannot flag these.

## Context

The external API already persists project-scoped withdrawal intents. V1 needs
to carry an admitted Ethereum, BSC, or dynamic-EVM withdrawal through real
node estimation, local signing, broadcast, canonical confirmation, and ledger
settlement without creating a second source of money truth.

This boundary supports EVM-native assets and allowlisted ERC-20 assets. It does
not delegate custody or transaction history to Binance, OKX, or another
exchange. The admitted node is an infrastructure provider, the configured
treasury wallet is the signer, PostgreSQL owns execution state, and the
canonical node ingestion runtime owns confirmation evidence.

Sending a signed transaction is an inherently ambiguous operation. A timeout
or connection error does not prove that the node rejected the transaction.
Re-signing with a different nonce or releasing held funds after such an error
could spend twice. V1 therefore needs an immutable signed intent and an
explicit reconciliation lane.

## Decision

### 1. Put one durable boundary before the first network send

The API queues a withdrawal; it never signs or broadcasts in the request
transaction. The outbound worker may claim only withdrawals for the exact
runtime network UUIDs bound during canonical provisioning.

Before any network send, one PostgreSQL transaction:

1. re-locks the live fenced withdrawal lease;
2. validates the durable network, destination, asset, amount, and fee policy;
3. reserves the exact principal and a maximum native-asset network fee;
4. allocates one EVM account nonce under a fenced nonce state;
5. builds and locally signs one native or ERC-20 transaction;
6. serializes, decodes, and verifies the signed transaction;
7. persists its protocol identity, transaction hash, SHA-256 digest, exact wire
   bytes, signer identity, nonce allocation, and first broadcast attempt.

The transaction performs no node send. Its commit is the v1 outbound money
boundary: after it commits, principal and fee holds, nonce ownership, signed
evidence, and attempt identity move together or not at all.

Signed bytes and signer material are never returned by the external API and
must not appear in logs, errors, events, tickets, or approval evidence.

### 2. Keep outbound disabled and harmless by default

`EVM_OUTBOUND_ENABLED` defaults to `false`. When disabled,
`EVM_OUTBOUND_POLICIES_JSON` must be blank or an empty array and the canonical
runtime exposes only its ingestion tasks. Supplying a non-empty policy while
disabled is a startup error; configuration is not silently retained for a
future accidental enablement.

When enabled, there must be exactly one policy for every initialized EVM chain
ID and no policy for any other chain. Missing, duplicate, unexpected, zero, or
negative chain IDs fail provisioning before outbound tasks are exposed.

`MODE=mainnet` with an initialized EVM network requires both
`EVM_CANONICAL_ENABLED=true` and `EVM_OUTBOUND_ENABLED=true`. This is an
admission gate, not mainnet approval. Testnet may keep outbound disabled while
validating ingestion independently.

### 3. Decode one strict, reviewable policy document

`EVM_OUTBOUND_POLICIES_JSON` is a JSON array. The decoder rejects unknown
fields, trailing data, `null`, duplicate chain entries, and incomplete or
extra runtime coverage. Atomic fee ceilings are canonical positive base-10
strings: signs, whitespace, leading zeroes, fractions, exponent notation, and
values wider than 256 bits are rejected.

Every basis-point multiplier is in the inclusive range `10000..100000`
(`1x..10x`), and the fee choices must satisfy
`slow <= normal <= fast`. There is no inherited network policy and no
mainnet policy default.

The following is a development shape example, not an approved mainnet policy:

```json
[{"chain_id":11155111,"gas_headroom_bps":12000,"base_fee_headroom_bps":20000,"slow_fee_multiplier_bps":10000,"normal_fee_multiplier_bps":12000,"fast_fee_multiplier_bps":15000,"maximum_gas_limit":500000,"maximum_fee_per_gas_atomic":"100000000000","maximum_total_fee_atomic":"50000000000000000"}]
```

### 4. Estimate native and ERC-20 transfers against the admitted node

Estimation reads the latest header, pending nonce, gas estimate, and fee data
under the configured observation timeout.

- A native transfer estimates a call from the treasury address to the
  canonical EIP-55 destination with the requested atomic value.
- An ERC-20 transfer estimates a zero-native-value call to the canonical
  lowercase allowlisted contract with ABI `transfer(destination, amount)`
  calldata.

The estimated gas is rounded up by `gas_headroom_bps` and rejected above
`maximum_gas_limit`.

When the latest header has no base fee, the worker builds a legacy transaction:
the node gas-price suggestion is rounded up by the withdrawal's durable
`slow`, `normal`, or `fast` multiplier.

When the latest header has a base fee, the worker builds an EIP-1559
transaction. The priority-fee suggestion is rounded up by the durable fee
multiplier; the observed base fee is rounded up by
`base_fee_headroom_bps`; their sum is the maximum fee per gas.

Both modes fail before signing when the fee per gas exceeds
`maximum_fee_per_gas_atomic` or when
`gas_limit * fee_per_gas` exceeds `maximum_total_fee_atomic`. Node reads that
fail before signing are safe to retry with bounded delay because no execution
evidence was created.

### 5. Keep the signed intent stable after preparation

The persisted signed intent is immutable. Its chain ID, nonce, source,
destination, asset contract, amount, gas limit, fee mode, fee values, wire
bytes, digest, and derived transaction hash are one identity.

Every initial send and reconciliation rebroadcast uses those exact persisted
bytes. V1 does not replace, speed up, cancel, or re-sign an ambiguous intent.
Any future replacement policy requires a separate ADR that proves nonce,
reservation, and accounting safety.

### 6. Treat every uncertain send as reconciliation-owned

The worker renews its lease after estimation and before preparation. It then
sends the exact prepared bytes under the broadcast timeout.

- A provider acknowledgement is accepted only when its transaction hash equals
  the hash derived from the persisted signed bytes.
- A send error is classified as ambiguous; it is never treated as proof that
  the transaction did not land.
- If acknowledgement persistence is uncertain, the same attempt becomes
  ambiguous.
- Cancellation or process interruption after signing has a bounded cleanup
  path that also marks the attempt ambiguous.

An ambiguous transition keeps both reservations and the nonce allocation live,
records safe redacted error context, and creates one durable reconciliation
case. The normal broadcast worker must not claim it again.

### 7. Recover unsigned and prepared lease expiry differently

The recovery worker uses database time and fenced row locks.

An expired claim with no reservation, nonce, signed intent, or broadcast
attempt can be safely requeued. It becomes failed after its durable maximum
attempt count.

An expired claim with a complete prepared signed attempt is not requeued as
fresh work. Recovery marks that attempt ambiguous and creates reconciliation
work while preserving the exact bytes, holds, nonce, and fencing evidence.
Malformed cryptographic evidence requests operator attention; contradictory
structural evidence fails closed for investigation.

### 8. Reconcile ambiguity with the exact persisted bytes

The durable reconciliation store already provides single-owner claim, renewal,
bounded retry, expiry recovery, attempt exhaustion, and operator-attention
transitions. It defensively reloads immutable evidence from PostgreSQL and
redacts signed bytes from formatted values.

Rebroadcast preparation persists a reconciliation-owned `started` attempt
before authorizing a send. Concurrent or replaying workers receive
`send_required=false`. Acceptance requires the exact persisted transaction
hash. Another uncertain send remains ambiguous and schedules a fenced retry or
operator attention without releasing money or nonce evidence.

The recurring executor claims a case, checks for the exact transaction hash,
checks the admitted signer nonce only after a true not-found result, prepares
the exact persisted rebroadcast, sends it through the case's admitted network,
and persists the accepted or ambiguous result. Its fourth global task uses the
bounded `EVM_OUTBOUND_RECONCILIATION_POLL_INTERVAL` cadence. Normal, race,
provider-error, nonce-advanced, exact-observation, exact-rebroadcast, and
ambiguous-send evidence is present. Mainnet activation still requires the
remaining gates below and approved annex values.

### 9. Settle only from canonical node-ingested evidence

The settlement worker does not query a node or indexer. It links a broadcast
withdrawal to the canonical `chain_transactions` row with the same network and
transaction hash. Detected or confirming transactions move the withdrawal to
`confirming` but do not consume holds.

Broadcast claims, canonical settlement, expired prepared/unsigned recovery,
and reconciliation claims are all restricted to the immutable runtime network
allowlist composed into the worker. An empty allowlist fails closed; a worker
cannot consume another runtime's shared withdrawal rows.

Terminal settlement requires the shared confirmation runtime to mark that
transaction confirmed with a receipt outcome, exact network fee, confirmed
time, and the admitted signer as sender.

- A successful execution consumes the exact principal reservation and the
  actual native network fee.
- A protocol revert releases the principal, consumes the actual native network
  fee, and fails the withdrawal non-retryably.
- The actual fee must fit inside the reserved maximum.
- The matching nonce allocation becomes confirmed.
- Project transaction visibility, ledger postings, reservation transitions,
  withdrawal state, nonce state, and deterministic outbox events commit in one
  transaction.

Contradictory settlement evidence fails closed. A transaction that becomes
non-canonical after settlement follows the durable reorg contract below.

### 10. Fence and reverse canonically orphaned outbound effects

The schema holds one durable, generation-numbered reorg case for every
withdrawal inclusion that leaves the canonical chain. A case pins the
withdrawal, signed intent, nonce allocation, chain transaction, former block,
former withdrawal/transaction state, affected principal and fee accounts, and
every accounting reversal. Case identity, account fences, and posting links
are guarded and append-only; the down migration refuses to discard evidence.

The live scanner projects every affected outbound transaction inside the same
database transaction that rewinds the canonical range. Projection failure
rolls the rewind back and halts the checkpoint with
`reorg_projection_failed`; the scanner never advances past an unaccounted
orphan.

For a pre-settlement withdrawal, existing principal and fee holds remain in
place and all affected accounts become non-spendable. For a successfully
settled withdrawal, the projector appends exact reversals for both principal
and actual network-fee postings. For a protocol-reverted withdrawal, it
reverses the consumed network fee only, while also fencing the released
principal account. Terminal withdrawal, reservation, signed-intent, nonce,
and original posting rows remain immutable.

The external API preserves those internal terminal rows as
`last_settled_status`, but exposes the effective withdrawal status as
`reconciliation_required` or `operator_attention`. A balance behind any open
reorg fence reports `spendable=false` and an available amount of exactly zero;
confirmed and held amounts remain visible for reconciliation.

Automatic recovery is intentionally narrow. When the exact same signed
transaction hash and immutable envelope is included and confirmed again, the
projector appends reversal-of-reversal debits, resolves that generation, and
reactivates only accounts no other unresolved case owns. Replays are
idempotent and another orphan creates the next generation, with a recursively
linked posting chain. A changed transaction identity, fee, receipt outcome,
effects, unavailable evidence, or operator-attention case never auto-resolves;
it stays fenced and requires the operator procedure and authorization that
remain release gates.

Outbox keys include the relevant block hash so repeated
confirmed/reverted/reconfirmed cycles remain distinct while each individual
projection stays exactly once. Events and audit records contain safe IDs and
statuses only; signed wire bytes and signer material are never emitted.

Project asset accounts are durable ledger identities, not disposable balance
rows. The schema therefore prohibits creating a `closed` account and every
new `active`/`frozen` to `closed` transition in v1: an account that is zero
today may still need a canonical
reorg debit or a same-hash reappearance posting later. Operational money
control uses `active` and `frozen` only. There is no v1 application closure
caller. Rolling that guard back is permitted solely as a controlled deployment
rollback with all money/scanner workers stopped and direct account-status SQL
updates prohibited until the guard is restored or migration 8 removes the
ledger schema. Any future closure workflow must first define and test a
durable drain and reorg protocol; it may not rely on a momentary zero balance.

### 11. Make task topology conditional and explicit

For `N` provisioned EVM networks, canonical ingestion owns this base:

- `canonical-evm-live-<uuid>`, `canonical-evm-confirmation-<uuid>`, and
  `canonical-evm-watchdog-<uuid>` for every network;
- one global `canonical-evm-history-backfill` task.

Enabling outbound adds exactly four global tasks, not four tasks per network:

- `canonical-evm-withdrawal-broadcast`;
- `canonical-evm-withdrawal-settlement`;
- `canonical-evm-withdrawal-recovery`;
- `canonical-evm-withdrawal-reconciliation`.

Enabling the consolidation lane adds a third group, the names in
`evmsweep.SweepTaskNames()`. There is therefore no single arithmetic total:
`validateCanonicalEVMTasks` in `application/backend/internal/app/chains/evm.go`
composes the exact expected set from all three inputs — the provisioned network
IDs, whether outbound is enabled, and whether sweeping is — and that function,
not a formula stated here, is the task contract. Accepted evidence must match
the set it computes for the deployment's own configuration; mainnet requires
outbound enabled. Any missing, duplicate, legacy, or unexpected task aborts the
whole task plan before the scheduler registers the first job.

## Configuration and safe defaults

These defaults are safe development controls, not mainnet recommendations.
Every enabled mainnet deployment must replace the applicable `TBD` cells in
the annex with reviewed values and evidence.

| Setting | Safe development default | Validation and meaning | Mainnet approved value |
| --- | ---: | --- | --- |
| `EVM_OUTBOUND_ENABLED` | `false` | Mainnet EVM requires `true`; enabled mode requires exact policy coverage | **TBD approval** |
| `EVM_OUTBOUND_POLICIES_JSON` | blank | Blank or `[]` only while disabled; strict array with one entry per runtime chain while enabled | **TBD exact JSON and hash** |
| `EVM_OUTBOUND_LEASE_DURATION` | `2m` | At least `1µs`; at most `5m` | **TBD approval** |
| `EVM_OUTBOUND_OBSERVATION_TIMEOUT` | `30s` | At least `1µs`; at most `2m`; shorter than lease | **TBD approval** |
| `EVM_OUTBOUND_BROADCAST_TIMEOUT` | `30s` | At least `1µs`; at most `2m`; shorter than lease | **TBD approval** |
| observation plus broadcast timeouts | derived `1m` | Sum must be strictly shorter than lease | **TBD resolved evidence** |
| `EVM_OUTBOUND_RETRY_DELAY` | `15s` | At least `1µs`; at most `24h` | **TBD approval** |
| `EVM_OUTBOUND_BROADCAST_POLL_INTERVAL` | `10s` | At least `1µs`; at most `24h` | **TBD approval** |
| `EVM_OUTBOUND_SETTLEMENT_POLL_INTERVAL` | `15s` | At least `1µs`; at most `24h` | **TBD approval** |
| `EVM_OUTBOUND_RECOVERY_POLL_INTERVAL` | `30s` | At least `1µs`; at most `24h` | **TBD approval** |
| `EVM_OUTBOUND_RECONCILIATION_POLL_INTERVAL` | `10s` | At least `1µs`; at most `24h` | **TBD approval** |

Each object in `EVM_OUTBOUND_POLICIES_JSON` has this exact schema:

| JSON field | Units/type | Validation and meaning | Mainnet approved value |
| --- | --- | --- | --- |
| `chain_id` | positive signed 64-bit integer | Exact initialized EIP-155 chain ID; unique and complete runtime coverage | **TBD per network** |
| `gas_headroom_bps` | basis points | `10000..100000`; rounds the node gas estimate upward | **TBD per network** |
| `base_fee_headroom_bps` | basis points | `10000..100000`; rounds observed EIP-1559 base fee upward | **TBD per network** |
| `slow_fee_multiplier_bps` | basis points | `10000..100000` and not above normal | **TBD per network** |
| `normal_fee_multiplier_bps` | basis points | `10000..100000`, between slow and fast | **TBD per network** |
| `fast_fee_multiplier_bps` | basis points | `10000..100000` and not below normal | **TBD per network** |
| `maximum_gas_limit` | positive unsigned 64-bit gas units | Absolute post-headroom gas ceiling | **TBD per network** |
| `maximum_fee_per_gas_atomic` | canonical positive decimal string | Native atomic units; at most 256 bits | **TBD per network** |
| `maximum_total_fee_atomic` | canonical positive decimal string | Native atomic units; caps `gas_limit * fee_per_gas`; at most 256 bits | **TBD per network** |

## Mainnet outbound sign-off annex

Duplicate the per-network table for every enabled EVM network. No field may
inherit a testnet value or say “use default.” A missing value or approval
blocks the whole EVM bundle.

### Deployment-wide record

| Required field | Approved mainnet value | Evidence/change ticket | Approver and UTC date |
| --- | --- | --- | --- |
| Deployment environment, `MODE`, activation window, and rollback owner | **TBD** | **TBD** | **TBD** |
| Exact `EVM_CANONICAL_ENABLED` and `EVM_OUTBOUND_ENABLED` values | **TBD** | **TBD** | **TBD** |
| Exact runtime network count `N` and ordered UUID/EIP-155 set | **TBD** | **TBD** | **TBD** |
| Exact `EVM_OUTBOUND_POLICIES_JSON` and SHA-256 digest | **TBD** | **TBD** | **TBD** |
| Lease, observation, broadcast, and retry durations | **TBD** | **TBD** | **TBD** |
| Broadcast, settlement, recovery, and reconciliation poll intervals | **TBD** | **TBD** | **TBD** |
| Resolved timeout relationships and scheduler timeout for each outbound task | **TBD** | **TBD** | **TBD** |
| Exact canonical base task list | **TBD** | **TBD** | **TBD** |
| Exact four-task outbound extension and total task list | **TBD** | **TBD** | **TBD** |
| Outbound owner/replica identity policy and failover procedure | **TBD** | **TBD** | **TBD** |

### Per-network record

| Required field | Approved mainnet value | Evidence/change ticket | Approver and UTC date |
| --- | --- | --- | --- |
| Network name, blockchain UUID, EIP-155 chain ID, and CAIP-2 identity | **TBD** | **TBD** | **TBD** |
| Node provider, endpoint secret reference, observed chain ID, and legacy/EIP-1559 capability | **TBD** | **TBD** | **TBD** |
| Immutable signer-binding ID, profile, coin type, main address, and derivation path | **TBD** | **TBD** | **TBD** |
| Native asset ID, symbol, decimals, and withdrawal/fee eligibility | **TBD** | **TBD** | **TBD** |
| Every enabled ERC-20 asset ID, contract, symbol, decimals, and withdrawal eligibility | **TBD** | **TBD** | **TBD** |
| `gas_headroom_bps` | **TBD** | **TBD** | **TBD** |
| `base_fee_headroom_bps` | **TBD** | **TBD** | **TBD** |
| slow/normal/fast fee multiplier basis points | **TBD** | **TBD** | **TBD** |
| `maximum_gas_limit` | **TBD** | **TBD** | **TBD** |
| `maximum_fee_per_gas_atomic` and human-readable native equivalent | **TBD** | **TBD** | **TBD** |
| `maximum_total_fee_atomic` and human-readable native equivalent | **TBD** | **TBD** | **TBD** |
| Estimation fixtures for native and every admitted ERC-20 transfer shape | **TBD** | **TBD** | **TBD** |
| Slow/normal/fast legacy and EIP-1559 cap-boundary fixtures | **TBD** | **TBD** | **TBD** |
| Insufficient-balance, node-timeout, ambiguous-send, and exact-rebroadcast evidence | **TBD** | **TBD** | **TBD** |
| Canonical success/revert settlement and exact principal/fee posting evidence | **TBD** | **TBD** | **TBD** |

## Remaining production gates

Acceptance of this ADR does not declare Fiatless v1 production-ready:

- implement EVM native/ERC-20 sweeping and its separate treasury, gas-funding,
  idempotency, and reconciliation contract;
- extend the deterministic native external-API-to-node-to-canonical-settlement
  E2E through ERC-20 success, protocol revert, timeout, crash/restart, replica,
  failover, contradictory-reappearance/operator-attention handling, and opt-in
  funded testnet evidence;
- approve alerts, dashboards, backup/restore, signer controls, reconciliation
  and reorg operator procedures, soak, canary, and every annex value.

## Consequences

- Outbound cannot be enabled partially for one initialized network inside the
  shared EVM process.
- An estimate above a configured cap fails before signing; raising a cap is an
  explicit reviewed configuration change.
- Once signed evidence exists, ambiguity is resolved using the same transaction,
  never by assuming failure or manufacturing a replacement.
- The legacy EVM/BSC/dynamic-EVM sweep route is not registered and EIP-155
  asset states advertise `sweep_enabled=false`. Migration 13 disables any
  pre-existing advertised EVM sweep capability without a rollback that could
  silently re-enable money movement. Only the future durable sweep engine may
  reactivate it through an audited asset-state workflow.
- Indexers cannot confirm or settle an outbound withdrawal.
- An unresolved canonical outbound reorg makes every linked principal/fee
  account non-spendable and excludes the withdrawal from canonical settlement
  claims until the case is safely resolved.
- The disabled testnet task plan and enabled/mainnet task plan have different,
  explicit cardinalities; evidence must name which mode was tested.
