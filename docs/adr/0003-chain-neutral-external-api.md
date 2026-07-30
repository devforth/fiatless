# ADR 0003: Chain-neutral external API and asynchronous command boundary

- Status: accepted for v1 implementation; mainnet remains blocked by the gates below
- Date: 2026-07-11
- Contract: `docs/openapi/fiatless-v1.yaml`
- Related: ADR 0001 (bootstrap API authentication), ADR 0002 (confirmation policy and progress)

## Context

Fiatless currently exposes chain-specific routes whose request handlers allocate
wallets or broadcast withdrawals synchronously. Those routes use different
request fields and asset selectors, expose inconsistent amount representations,
and couple an HTTP timeout to node, signer, scheduler, and repository behavior.
They are useful compatibility surfaces during the v1 migration, but they are not
a safe contract for external payment platforms.

The v1 API must support Bitcoin, TRON, Solana, XRPL, BSC, and dynamically added
EVM networks without making an integrator understand the internal chain package.
SPL Token, Token-2022, and XRPL issued currencies are v1 assets, not future
extensions. Historical indexers and the live parser must converge into the same
transaction read model. Wallet allocation and withdrawals must survive process
restarts, client retries, provider failures, and long confirmation times.

GitNexus traces confirm that the existing wallet path increments legacy
derivation state inside the call, while the existing EVM withdrawal route calls
amount validation and chain-specific broadcast helpers directly. The new API
therefore cannot be a rename or thin proxy around those handlers.

## Decision

Fiatless will add a separate `/api/v1` chain-neutral application boundary whose
normative contract is the OpenAPI file referenced above. The implemented
subset has ten method/path operations:

| Method | Path | Required scope | Meaning |
|---|---|---|---|
| `GET` | `/networks` | `ledger:read` | Discover concrete and dynamic networks |
| `GET` | `/assets` | `ledger:read` | Discover network-scoped canonical assets |
| `POST` | `/wallets` | `wallets:write` | Queue wallet allocation |
| `GET` | `/wallets` | `ledger:read` | Filter project wallets by external ID/network/status |
| `GET` | `/wallets/{id}` | `ledger:read` | Poll allocation and history-sync state |
| `GET` | `/wallets/{id}/balances` | `ledger:read` | Read exact project custody balances for the wallet's network |
| `GET` | `/transactions` | `ledger:read` | Filter canonical project transactions |
| `GET` | `/transactions/{id}` | `ledger:read` | Read one canonical chain transaction and confirmations object |
| `POST` | `/withdrawals` | `withdrawals:write` | Queue a withdrawal intent |
| `GET` | `/withdrawals/{id}` | `ledger:read` | Poll broadcast and confirmation state |

The API does not expose chain-specific create-wallet, token-selection, balance,
or withdraw verbs. Network and asset UUIDs select behavior. The implemented
network DTO is deliberately minimal: identity/display fields, explorer URL, an
optional active confirmation policy, and creation time. Network family, status,
health, address-format, parser, sweep, and other capability projections are not
yet authoritative and therefore are not advertised. The richer network
capability projection from the v1 plan is deferred behind a mainnet gate.

Assets expose persisted lifecycle plus the effective `deposit`, `withdraw`, and
`sweep` flags produced by the persisted/runtime intersection defined below.
Clients must not infer behavior from a network name, asset symbol, standard, or
contract-address shape.

Wallet asset-account provisioning, webhook endpoint/delivery management,
sweeping/consolidation, and chain/asset administration remain
explicitly deferred routes. Internal outbox records are part of the durability
foundation, but this initial contract does not falsely advertise a webhook API.

## Authentication, project scope, and authorization

Every endpoint requires `Authorization: Bearer <credential>`. Authentication
produces a principal containing the credential ID, its immutable project UUID,
and explicit scopes. Project selection is never accepted from a URL, query
parameter, `X-Project-ID` header, or JSON property. Strict JSON decoding rejects
an attempted `project_id` property rather than ignoring it.

All project-owned reads and writes include the principal's project ID in the
repository predicate. A syntactically valid wallet or withdrawal UUID belonging
to another project returns the same `404 resource_not_found` response as a
missing UUID. Catalog rows may be globally defined. The current catalog is
restricted to the runtime-enabled network UUID set and requires an active
authenticated project; it does not yet implement project-specific capability
overrides. An empty enabled-network set is valid and returns empty catalogs
while commands fail closed. Existing project-owned resources remain readable
if a network is later removed from that runtime set.

There are no wildcard scopes and no implicit scope hierarchy. `wallets:write`
does not grant `ledger:read`; `withdrawals:write` does not grant either one.
Admin scopes from ADR 0001 are not part of this external contract.

## Asynchronous wallet allocation

`POST /wallets` requires an `Idempotency-Key`, `network_id`, non-empty
`external_id`, and at least one `asset_id`. The optional `address_type` must
equal the initialized manager's runtime capability; omission selects that exact
type. Asset IDs pin the current deposit-capable allowlist revisions and must
also be admitted by the runtime workflow snapshot. Canonical EVM native and
ERC-20 assets are the only standards currently published. All other standards
fail closed until their complete allocation/activation workflows exist.
Unique `(project_id, network_id, external_id)` gives the caller a durable
business lookup. The handler validates only the facts needed to accept work,
then commits these facts in one database transaction:

1. a project-scoped idempotency claim and canonical request hash;
2. a wallet allocation record with `status=queued` and no address;
3. a durable worker job or equivalent leased command;
4. an outbox event describing the queued allocation.

It returns `202 Accepted`, the durable wallet UUID, `address: null`, and a
polling `Location`. `Idempotent-Replayed: true` is present only for a replay;
the header is absent on the first response. The single `address_type` field is
the normalized requested/default type while queued and the actual allocated
type once known. The response also contains nullable `routing_tag`, requested
`asset_ids`, nested `history_sync`, safe structured `failure`, and timestamps;
raw internal failure text is never exposed.

The handler does not derive a key, contact a node or indexer, or wait for
history. A PostgreSQL-clock leased worker reserves the next derivation index
atomically, derives and persists the public address without exposing key
material, revalidates pinned asset state under a database lock, and changes the
wallet to `active`. Readiness and terminal failure are observable through
`GET /wallets/{id}`. The outbox records future notification work, but webhook
delivery is a deferred external route and is not required for polling.

Allocation now enqueues a bounded historical-indexer job in the SAME transaction
that activates the address, through the chain module's activation hook. Every
canonical chain module that composes a history lane contributes one, so a wallet
is enrolled exactly when it becomes allocatable and the boundary H is frozen at
that moment rather than at whatever the worker later observed.

A chain whose history lane did not compose contributes no hook, and its wallets
stay at `history_sync.status='pending'` — which every consolidation query
requires to be `completed`. That combination is refused at startup rather than
run, because a deployment that enrolls nothing looks healthy and sweeps nothing.

History synchronization is a separate state from address readiness. An active
wallet can report `history_sync.status=pending` or `running`; `completed` and
`failed` are the other states. Clients can accept the address while
understanding that historical ledger coverage is not complete.

## Exact project custody balance projection

`GET /wallets/{id}/balances` is an authenticated `ledger:read` projection. The
wallet UUID is an ownership and concrete-network gate: a UUID outside the
credential-bound project returns the same `404` as a missing UUID. The returned
money is the project's canonical custody-ledger balance for that network, not
an address-specific or node-reported wallet balance. This distinction is
required by the current accounting model: `project_asset_accounts` are unique
per project and chain asset, and the same account is the reservation boundary
shared by withdrawal and sweep workers. The API and OpenAPI description must
not imply otherwise.

One PostgreSQL statement returns deterministic rows ordered by chain-asset UUID.
It includes the union of assets requested by the selected wallet and established
project asset accounts on the selected network. A requested asset with no
account activity is therefore represented by exact zeroes. Every row contains
`network_id`, `asset_id`, and canonical decimal strings calculated as follows:

```text
confirmed = SUM(credit posting amounts) - SUM(debit posting amounts)
held      = SUM(active withdrawal reservation amounts)
available = confirmed - held
```

All append-only postings participate, including settlement, adjustment, and
reversal directions already validated by their database provenance. Only
`status=active` reservations are holds. `released` and `consumed` reservations
remain immutable audit evidence but do not reduce availability. Reservations
are durable holds, not leases, and the schema deliberately has no `expired`
status; worker lease expiry never releases money. If a future migration adds a
new terminal state, it requires an explicit ADR/OpenAPI decision before this
projection changes.

Confirmed and available values may be negative after an audited debit or an
exceptional reconciliation/reorg condition. They are returned exactly and never
clamped, because clamping would hide accounting deficits. Held is non-negative;
zero is emitted as the string `"0"`. The query uses PostgreSQL `NUMERIC` and the
Go exact-amount scanner/JSON string encoder only. It performs no node, public
indexer, signer, legacy wallet-balance, or floating-point call. A single SQL
statement gives each response a coherent posting/hold snapshot.

## Deferred route families

The following plan-approved resources are deliberately outside the initial
ten-operation subset and require their own persistence, policy, and contract
tests before being added to OpenAPI:

- `POST/GET /wallets/{wallet_id}/asset-accounts` for SPL ATA/token-account and
  XRPL trust-line provisioning and readiness;
- webhook endpoint and delivery management, signature rotation, replay, and
  dead-letter operations;
- `/admin/...` chain/asset registration, quarantine, sweeps, consolidations,
  and retry controls.

The initial `asset_ids` wallet field pins prerequisites but does not substitute
for the future asset-account resource or provision an ATA/trust line. No
undocumented route is required to use the ten-operation API.

## Asynchronous withdrawals and the money boundary

`POST /withdrawals` also requires an `Idempotency-Key`. The request declares
`source=treasury`, `asset_id`, an exact amount string, destination address plus
an optional type (`address`, `wallet_owner`, or `token_account`), an optional
unsigned 32-bit XRPL tag, and `fee_policy=slow|normal|fast`. Non-null memos are
rejected because no chain-specific byte encoder is implemented in this slice.
The asset selects the concrete network; a request cannot provide a separate
`network_id`. The handler accepts scaled exact input such as `125.500000` and
normalizes it to `125.5` before hashing or persistence.

Before hashing or persistence, the HTTP path loads immutable asset codec
identity and runs the pure destination validator. The request transaction runs
the same validator again before inserting the idempotency claim, withdrawal,
and outbox event. It enforces Bitcoin network and P2PKH/P2SH/Bech32/P2TR forms;
strict EIP-55 EVM addresses for Ethereum, BSC, and `evm-<chain-id>`; canonical
TRON Base58Check; canonical 32-byte Solana keys; XRPL classic addresses and
uint32 tags; the asset/destination-type matrix; and rejection of known zero or
system destinations. Canonical address/tag/memo values are hashed and stored.

Pure validation cannot establish Solana token-account mint/program/owner state,
XRPL destination-tag policy or trust-line state, live fees, reserves, rent, or
Token-2022 extension compatibility. The future withdrawal worker must re-run
the pure validator and perform those node-backed preflights before signing. No
queued intent may reach signing when a required preflight is absent.

The handler returns `202 Accepted` with
`status=queued`. The response contains the asset-derived `network_id`, canonical
amount, nested destination, nullable `chain_transaction_id` and `tx_hash`, the
linked canonical `transaction` envelope when available, safe structured
`failure`, and timestamps including nullable `completed_at`. It does not expose
`raw_amount`, raw internal errors, or invented reconciliation values.
Acceptance explicitly does not mean funds were reserved, fees were estimated,
a signature exists, or a transaction was broadcast.

A withdrawal worker owns the state machine:

```text
queued -> signing -> broadcast -> confirming -> confirmed
       -> failed | cancelled
```

Each transition is durable, audited, retry-safe, and emitted transactionally to
the outbox. The signer and broadcaster use a stable intent ID so a lease expiry
or process crash cannot create an untracked second payment. Network-specific
workers enforce Bitcoin coin selection, EVM/TRON gas, Solana rent and token
accounts, and XRPL reserve/trust-line/tag rules.

The neutral HTTP request path must never call a legacy `Withdraw` handler,
wallet-manager `Withdraw` method, sweeping scheduler, RPC client, or signer.
There is no fallback that translates `/withdrawals` into a synchronous
chain-specific route. Legacy money-moving routes remain a temporary testnet or
operator compatibility surface and must be disabled before mainnet.

## Idempotency semantics

The idempotency namespace is the credential-bound project and is shared by all
POST operations. The canonical hash includes the operation name, project ID,
and normalized request body. It never includes volatile headers or a caller-
supplied project selector.

The header is mandatory, printable ASCII, and at most 255 bytes. Its absence is
`400 idempotency_key_required`; an invalid value is `400 invalid_request`.
Unsupported POST content types are rejected separately as
`415 unsupported_media_type`.

- The first request atomically claims the key before creating a resource.
- The same key, operation, and normalized body returns the stored status,
  headers, and body without creating another job or outbox event. In particular,
  `125.500000` and `125.5` hash to the same withdrawal request.
- The same key with a different operation or body returns
  `409 idempotency_key_conflict`.
- A duplicate request whose first transaction is still being finalized returns
  the stored response when available or `409 idempotency_in_progress` with a
  retry indication; it never runs the command concurrently.
- The v1 retention period is 24 hours. Before `expires_at`, replay and conflict
  behavior is unchanged. At the exact boundary (`expires_at <=
  clock_timestamp()`), the next command locks and transactionally replaces the
  expired claim. PostgreSQL's clock is authoritative, concurrent replacements
  still produce one new resource, and a failed replacement restores the old
  claim on rollback.
- Expiry releases only the project/key namespace. It never mutates or deletes
  the resource, response-era outbox event, or other durable artifacts created
  by the expired request. No background cleanup service participates in key
  reuse.

## Exact monetary values

All request and response amounts are JSON strings containing a plain decimal.
Exponent notation, JSON numbers, leading plus signs, and ambiguous leading
zeroes are rejected. Input scale is accepted, so `"125.500000"` is valid, but
the parsed value is normalized before canonical request hashing, persistence,
replay snapshots, and output; that example becomes `"125.5"`. Withdrawal
amounts are greater than zero.

For `atomic_integer` assets, the service converts the display string to an
integer using the asset's exact decimal count and rejects excess precision. For
`xrpl_decimal`, the service applies XRPL issued-value precision and exponent
rules without inventing a decimal count. Fees are normally charged in the
network's native asset. The current transaction envelope exposes canonical
`fee` when representable and lossless `raw_fee` as a fallback; it does not yet
project a fee-asset UUID. Floating point is not
permitted in handlers, persistence, jobs, webhooks, AdminForth, or client-facing
estimates.

## Cursor pagination and stable errors

Every collection returns `{data,page:{next_cursor,has_more}}` and accepts a
bounded limit (default 50, maximum 100). A v1 cursor is an opaque base64url JSON
payload followed by a dot and a base64url HMAC-SHA-256 signature. The signed
payload contains the format version, non-secret key ID, RFC 3339 Nano
`created_at` position, UUID tie-breaker, exact expiry, and a SHA-256 scope. The
scope binds the authenticated project UUID, exact list operation, and canonical
query filters. It deliberately excludes `cursor` and `limit`: changing the
bounded page size does not change the ordered result set, while changing any
filter does. Clients must not parse or modify the token.

The dedicated `API_CURSOR_HMAC_KEY` is an unpadded base64url encoding of exactly
32 random bytes and must be identical across API replicas. It is never derived
from or reused as an API credential, database password, wallet key, or
AdminForth secret. `API_CURSOR_KEY_ID` defaults to `v1`.
`API_CURSOR_TTL` defaults to 15 minutes and is bounded from 1 minute through 24
hours. A cursor is valid only while `now < exp`; it is invalid at the exact
expiry boundary. Unknown versions/key IDs, malformed or non-canonical legacy
unsigned tokens, signature tampering, expiry, and project/resource/filter drift
all return the same stable `400 invalid_request` / `invalid cursor` response
before persistence is called.

v1 rotation is intentionally fail-closed and immediate: deploy the same new
32-byte key and a new key ID to every replica in one coordinated restart. All
old cursors then fail, and clients restart pagination from the first page.
There is no legacy-token or previous-key grace period before launch. The short
TTL bounds client disruption and avoids retaining another live secret. Add an
overlapping verification key ring only if measured availability requirements
later require zero-interruption cursor rotation.

Rows sort reverse-chronologically by creation time and immutable UUID. The
global transaction list supports optional `wallet_id`, `network_id`, `asset_id`,
`status`, `source=deposit|withdrawal|sweep|manual`, `tx_hash`, inclusive
`created_from`, exclusive `created_to`, `confirmation_mode`, and
`scanner_stale`. All supported filters are project-scoped before pagination.
Detail and list rows use the same non-lossy chain envelope: network, hash,
all project-scoped `sources` (ordered deposit, withdrawal, sweep, manual),
status, nullable inclusion, confirmations, canonical/raw fee,
sender/recipient, confirmation/reversion times, and creation/update times. It
does not invent a single wallet, asset, direction, or amount for a transaction
that can contain multiple effects. Event/effect arrays are deferred until their
projection is implemented.

All responses echo `X-Request-ID`. Every error uses the same envelope:

```json
{
  "error": {
    "code": "invalid_request",
    "message": "invalid request field: amount"
  },
  "request_id": "9481da45-9ae5-4fce-a252-0190235a8f45"
}
```

The implemented stable vocabulary is `internal_error`,
`authentication_required`, `permission_denied`, `invalid_request`,
`unsupported_media_type`, `resource_not_found`, `resource_conflict`,
`idempotency_key_required`, `idempotency_key_conflict`,
`idempotency_in_progress`, `asset_unavailable`, and
`invalid_amount_precision`. Clients branch on `error.code`, not the human
message. Provider responses,
stack traces, SQL errors, RPC bodies, secrets, and signer details remain in
redacted server logs only. `401` includes a Bearer challenge; authenticated but
under-scoped calls return `403`; cross-project lookups return `404`.

## Confirmation representation

ADR 0002 remains authoritative. Both `GET /transactions` and
`GET /transactions/{id}` return the same `confirmations` DTO.
Count-based networks return numeric
`current`, `required`, `remaining`, and `progress_percent`. The inclusion block
counts as one, so the TRON acceptance fixture is `5 / 19` with 14 remaining.
`current_phase` and `target_phase` are required properties with explicit JSON
`null` in count mode.

Solana commitment, XRPL validated-ledger, and EVM safe/finalized-tag policies
return real `current_phase` and `target_phase`. Their numeric count fields and
`required_position` are required properties with explicit JSON `null`; the API
never manufactures a block denominator for a phase protocol. Scanner staleness,
policy ID/version, and calculation time are always present. AdminForth and
external clients render this object and do not recalculate it from a node head.

## Canonical asset identity, lifecycle, and capability

An asset key is unique together with its concrete network UUID:

- native: `native`, identity `{"kind":"native"}`;
- EVM ERC-20: `evm:erc20:<lowercase-0x-address>`;
- TRON TRC-10: `tron:trc10:<numeric-asset-id>`;
- TRON TRC-20: `tron:trc20:<canonical-Base58Check-address>`;
- original SPL Token: `solana:Tokenkeg...Q5DA:<mint>`;
- Token-2022: `solana:TokenzQd...PxuEb:<mint>`;
- XRPL issued currency: `xrpl:<canonical-currency>:<classic-issuer>`.

The exact Solana token program is part of identity. The same mint bytes under
the original Token Program and Token-2022 are distinct assets. An XRPL identity
includes both currency and issuer; non-XRP three-character codes preserve case,
and 160-bit custom codes use canonical uppercase hex. XRP is represented only
by the network's native asset. X-addresses are not issuer identities.

The persistence/API enum includes `native`, `evm_erc20`, `tron_trc10`,
`tron_trc20`, `solana_spl`, `solana_token_2022`, `xrpl_issued`, and the
migration-only `legacy_contract`. The last value must never be treated as a
known parser merely because it appears in the catalog.

Each asset response exposes `coin_id`, `network_id`, `asset_key`, `standard`,
`amount_model`, nullable `decimals`, the persisted `onchain_identity` object,
name/symbol/logo, lifecycle state and nullable `reason_code`, the three boolean
operation capabilities, `allowlist_revision`, nullable verified position/block
hash, the safe `verification` object, and creation time. The public identity and
verification objects intentionally remain forward-compatible JSON objects;
`asset_key` is the stable selector.

Registration alone does not activate an asset. State is one of
`pending_validation`, `pending_backfill`, `active`, `quarantined`, or
`rejected`. Deposit, withdraw, and sweep operations are permitted only when the
persisted state and corresponding capability allow them. Solana token-account,
XRPL trust-line, historical/live sync, and similar detail flags are not present
in the current DTO and must not be inferred from `standard`.

### Runtime workflow capability gate

Persisted `chain_asset_states` cannot prove that this process actually composed
the worker which will consume a command. The public API therefore freezes one
immutable runtime snapshot when the router is created and intersects each
persisted operation flag with the exact `(blockchain_id, standard)` row in that
snapshot. A missing row is false. Provider rows must belong to the publishing
chain's initialized runtime network set, and duplicate network/standard claims
fail startup.

For v1 the public catalog projects each chain module's own composed lanes. A row
is published per (network, standard) by the chain that owns the network, and the
listing intersects it with the persisted `chain_asset_states` flags — so a
capability is advertised only when BOTH the operator enabled it and this process
composed something that can perform it.

- deposit is true only when the runtime is ready and this process has an
  executable deposit-wallet allocation path for that standard;
- withdraw is true only when that chain's outbound worker was composed;
- sweep is true only when that chain's consolidation worker was composed AND the
  asset is named by this deployment's sweep policy.

Sweep is asset-exact rather than standard-exact, and the distinction is load
bearing. `allowlist_revision` already fences a newly ADMITTED asset: admission
moves every row on the network to a new revision in one transaction, so a process
pinned to the older one publishes nothing until it restarts. But opening a sweep
gate on an already-admitted asset publishes no revision, so that fence does not
fire. The published capability therefore carries the asset keys the process
composed a policy for, and an asset outside that set is not advertised — because
a sweep claim resolves its policy by {namespace, reference, asset_key} and skips
an asset with no entry silently, forever, while its deposits accumulate in
per-wallet addresses and never reach the treasury withdrawals spend.

Every chain module publishes capabilities. What each one currently claims:

| chain | native | tokens |
|---|---|---|
| EVM/BSC/dynamic | deposit, withdraw, sweep when composed | `evm_erc20` the same |
| Bitcoin | deposit; withdraw and sweep only off mainnet | — |
| Tron | deposit, withdraw, sweep when composed | `tron_trc20` the same |
| Solana | deposit, withdraw, sweep when composed | `solana_spl`: withdraw and sweep, **no deposit** |
| XRPL | deposit, withdraw, sweep when composed | `xrpl_issued`: withdraw only, **no deposit, no sweep** |

The three deliberate falsehoods are not oversights and each has a blocker:

- **SPL deposit** stays false until associated-token-account activation exists
  (G5). An SPL balance lives in an ATA that must exist and be rent-funded before
  the mint's tokens can be transferred to it; allocation derives the owner address
  and stops, so advertising the deposit promises an address the cluster rejects.
- **XRPL issued deposit** stays false until trust-line activation exists (G6), for
  the same reason. Issued **sweep** stays false with no end date: consolidating an
  IOU requires a trust line on the destination, and `XRPLProfile` refuses an
  issued asset key in a sweep policy at construction.
- **Token-2022 is absent entirely** rather than published false (G5). Its
  transfer-fee and transfer-hook extensions change what an observed amount MEANS,
  so a decoder that treated it as SPL would credit the wrong number.

The deposit falsehoods are enforced twice, and the second place is the one that
holds if a capability is ever published by mistake. Wallet allocation admits
`native`, `evm_erc20` and `tron_trc20` — the standards that receive deposits at
the derived account address — and refuses every other standard with
`asset_account_activation_required` before any wallet artifact is created. So a
TRC-20 deposit is advertised because it genuinely needs no per-token account,
while SPL and XRPL issued are refused at the command boundary as well as absent
from the catalog.

Bitcoin's mainnet withdrawal and consolidation lanes are refused at composition,
not merely unpublished, until G2 lands ambiguous-send recovery.

Migration-only legacy standards remain fail-closed: a capability is never
published for `legacy_contract`, and command transactions reject it before an
idempotency processing claim, wallet, withdrawal, reservation/hold, audit, or
outbox artifact is inserted.

Wallet creation requires at least one `asset_id`. Deposit and withdrawal gates
are rechecked inside the command transaction after looking for an existing
idempotency result but before creating any command artifact. Consequently an
exact completed idempotency replay remains available after a runtime capability
is disabled, while a new command or a different request hash cannot enter the
queue.

The non-empty asset-set rule is part of the first unreleased v1 contract; there
are no deployed completed empty-asset v1 claims to grandfather through the HTTP
validator. If that assumption changes before release, replay lookup must move
ahead of this shape validation under an explicitly versioned compatibility
rule.

This initial rule is intentionally process-local. A future split API/worker
deployment must replace the local deposit-task test with a durable, fenced,
fresh worker-coverage heartbeat keyed by workflow, network, standard, and
deployment generation. Until that protocol and its staleness policy are
approved, an API-only replica advertises deposit as false rather than assuming
another replica is healthy.

## Temporary narrow repository bridge

The chain-neutral application services may use a temporary bridge while legacy
models are being projected into the canonical schema. The bridge is a small,
consumer-owned interface, not `*repositories.Repositories`, a chain registry,
or a wallet manager. Its permitted responsibilities are limited to:

- reading canonical network/asset mappings and active capability projections;
- atomically reserving a legacy derivation index from the wallet-allocation
  worker and persisting the resulting public address;
- reading explicitly project-scoped legacy transaction rows while canonical
  event/effect projections are being cut over.

Every bridge method accepts the authenticated project UUID or a project-owned
aggregate already loaded with that UUID. It returns domain values, not GORM
models. It may not sign, broadcast, sweep, invoke HTTP handlers, expose a raw DB
handle, infer project scope, or create a synchronous money path. New intent,
idempotency, job, audit, and outbox writes use dedicated canonical repositories
and one transaction boundary.

The bridge is deleted after canonical writers and project foreign keys cover all
ten implemented operations. Its use is measured and logged so the remaining cutover surface
is visible.

## Mainnet gates

No network may enable this external API for mainnet money movement until all of
the following are complete and evidenced:

1. Replace or explicitly re-approve ADR 0001 bootstrap credentials with durable
   key creation, hashing, rotation, revocation, expiry, audit, and project rate
   limits. Mainnet has no generated default credential.
2. Add project ownership and database constraints for wallets, withdrawal
   intents, canonical transactions, idempotency claims, jobs, and webhook
   subscriptions; backfill and verify every pre-v1 row.
3. The leased wallet-allocation worker and its transactional outbox transitions
   are implemented. Implement the withdrawal worker, dead-letter operations,
   crash-after-broadcast reconciliation, and durable history enqueue after
   wallet activation.
4. Approve idempotency retention, canonical request hashing, concurrent replay,
   and cleanup rules. Prove duplicate POSTs cannot allocate twice or pay twice.
   The cursor sub-gate is implemented above: versioned HMAC-SHA-256 tokens are
   project/resource/filter-bound, expiring, and use the approved immediate
   fail-closed rotation policy.
5. Disable legacy synchronous withdrawal and sweeping HTTP routes. Prove the
   neutral handlers cannot reach a signer, broadcaster, or chain client.
6. Approve the per-network confirmation and stale-scanner values required by
   ADR 0002, including reorg windows and EVM tag-provider guarantees.
7. Complete each asset's historical boundary, existing-wallet coverage, and
   live handoff before reporting `active`; test indexer/live deduplication and
   reorg reversal.
8. The pure acceptance/transactional destination codec registry is implemented.
   Re-run it before signing and implement/approve node-backed fee, reserve,
   rent, token-account, trust-line, destination-tag, Token-2022 extension, and
   XRPL issued-currency preflights. No queued intent may reach signing without
   every applicable check.
9. Put signing keys behind the approved KMS/HSM or isolated signer boundary;
   document backup, recovery, access control, and key-compromise response.
10. Implement withdrawal limits, balance reservation, fee caps, destination
    controls, approval policy, and auditable operator intervention appropriate
    to the deployment's risk and compliance requirements.
11. Implement the deferred project-scoped webhook routes with signed payloads, replay protection,
    retry/dead-letter behavior, and polling parity. Webhook failure must never
    roll back a completed domain transition.
12. Pass contract tests generated from the OpenAPI document plus integration,
    concurrency, reorg, provider-outage, lease-expiry, signer-timeout, and chaos
    fixtures for every enabled network and asset standard.
13. Demonstrate redaction and observability: request/intent/event correlation,
    scanner and worker lag, stuck-state alerts, audit retention, and no secrets
    or raw provider errors in API responses.
14. Implement and contract-test an authoritative network health projection
    before adding health fields to `GET /networks`; document every value and
    safe default in an ADR before mainnet. Asset operation admission already
    uses the runtime workflow intersection described above.

Mainnet enablement is an explicit per-network and per-asset operation. A dynamic
EVM network never inherits Ethereum or BSC approval merely because it uses the
same execution model.

## Consequences

External integrators receive one stable contract with exact amounts, explicit
asset capabilities, reproducible confirmations, and safe retry behavior. HTTP
latency is separated from node and signer latency, and long-running work becomes
observable after restarts.

The design adds intent/job tables, workers, polling projections, an outbox, and
a temporary compatibility bridge. A caller must handle `202`, polling, and
lifecycle states instead of assuming a successful HTTP
response means on-chain completion. This complexity is intentional: synchronous
success cannot accurately represent multi-chain allocation, broadcast, and
finality.
