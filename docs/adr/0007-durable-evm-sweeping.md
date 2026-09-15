# ADR 0007: Durable EVM native and ERC-20 sweeping

- Status: Accepted through the v1 signed-preparation safety contract; execution remains disabled until broadcast recovery, accounting, reorg, custody, and operations gates are complete
- Date: 2026-07-21
- Updated: 2026-07-25
- Related: [ADR 0003](0003-chain-neutral-external-api.md), [ADR 0005](0005-canonical-evm-runtime-admission-and-handoff.md), [ADR 0006](0006-evm-outbound-execution-and-reconciliation.md)

> Migration numbers in this ADR are from the pre-v1 stream (tag
> `legacy-migration-baseline-v0`) and do not resolve against the current baseline;
> read them as history.

## Context

Fiatless must consolidate project-owned EVM deposit-wallet funds into the
network treasury for Ethereum, BSC, and dynamically configured EIP-155
networks. V1 supports both the native asset and allowlisted ERC-20 assets.

Sweeping is an internal custody transfer, not an exchange operation. Binance,
OKX, and other exchanges are not involved. PostgreSQL owns command, lease,
reservation, execution, and accounting state; the admitted node provides
protocol observations; the local signer owns keys.

The legacy sweep route is disabled. Migrations 18-26 form an intentionally
uncomposed durable planning and signed-preparation pipeline: migration 18 stores sessions/items; migration
19 stores native-balance observations; migration 20 stores native skip/transfer
plans; migration 21 stores ERC-20 token and source-native balance observations
at one exact canonical hash; and migration 22 stores ERC-20 skip decisions plus
one- or two-leg transaction shapes. Migration 23 bounds retained observation
and current fee-quote evidence and gives every immutable plan a per-item
generation. Migration 24 separates schema-owner, API, AdminForth, and dormant
sweep-writer database identities. Migration 25 adds exact, inert native-fee
reservations, shared withdrawal/sweep solvency, pre-nonce source ownership, and
atomic cancellation before signing. Migration 26 adds a custody-bound signer
resolver, shared withdrawal/sweep nonce allocation, exact immutable signed
bytes/hash/protocol identity, and one durable `started` attempt before any
possible send callback. That preparation boundary is verified but has no
production composition and cannot invoke a node sender, classify a callback
outcome, resolve ambiguity, consume a hold, post a fee, or settle a sweep.

The next release unit is migration 27 plus its Go owner: checkpoint-ordered
callback authorization, exact accepted/rejected/ambiguous evidence,
expired-started recovery, and exact-byte-only reconciliation. It must remain
uncomposed and unable to move funds until its schema, owner, crash matrix, and
final-send gate are verified. Canonical hold consumption, fee posting,
confirmation, reorg recovery, operations, and activation remain later gates.

## Decision

### 1. Use one fixed treasury per network

`evmsweep.Store.QueueSession` copies the lowercase address from the immutable
`chain_signer_bindings.main_address` row for its network. A caller cannot
choose a sweep destination, allowlist revision, or planning cutoff. The Go
repository locks and validates the active EIP-155 runtime, native/token
capability, signer, and healthy canonical checkpoint in the same transaction
that inserts the command.

An ERC-20 session additionally requires an active, sweep-enabled native asset
at the same allowlist revision because gas is paid in the native asset.

### 2. Keep one durable session per project, network, and asset

A nonterminal session is unique by `(project_id, blockchain_id,
chain_asset_id)`. Its request token is project-scoped. It pins:

- the current allowlist revision;
- a reviewed sweep-policy digest;
- the fixed treasury address;
- a database-time planning cutoff;
- a native PostgreSQL UUID keyset cursor.

The cursor is either null or the UUID of the last wallet examined. The final
page atomically changes `planning` to `planned` and clears the lease. Migration
18 exposes no execution state: the later execution migration will define the
fenced transition out of `planned` together with its owner and evidence.

### 3. Fence every planning owner

Claims use PostgreSQL time, `FOR UPDATE SKIP LOCKED`, a lease bounded to five
minutes, and a
strictly increasing fencing token. A claim increments both the fence and the
attempt count exactly once. A live lease cannot be stolen. An expired lease
cannot renew or advance state under its old fence; recovery must claim a new
fence. Heartbeats never shorten a lease. An expired final attempt is failed
durably and its queued item lanes are cancelled before later work proceeds.

Authoritative database drift is distinct from replica-local or transient
unavailability. A project suspension, capability/revision change, signer or
treasury change, or runtime-identity change fails the session with
`planning_policy_drift`. A replica that does not have the pinned deployment
policy returns `ErrPolicyUnavailable` without mutating the session, so rolling
deployments cannot destroy work created by a newer replica. An unhealthy or
temporarily missing canonical checkpoint returns `ErrCheckpointUnavailable`;
claims leave that session unowned and an already-owned page rolls back without
changing items or its cursor. Planning can resume after policy/checkpoint
availability is restored.

The v1 lock order for planning is:

1. sweep session;
2. current asset/runtime/checkpoint rows;
3. candidate deposit-wallet rows;
4. sweep item insertion.

Queueing takes a compatible row-exclusive table lock on the session table
before reading mutable chain policy. Every native/ERC-20 observer or planner
first takes a compatible session-table row-share lock before locating the item.
Evidence writers then acquire row locks in the order session, authoritative
project/asset/runtime/signer/checkpoint rows, custody item, explicit
observation, plan, and dependent legs, stopping at the last object relevant to
that slice. They release the first transaction before read-only RPC and repeat
every material authority, checkpoint, custody, projection, observation, and
existing-evidence check in a second short transaction. Migrations 19-22 acquire
session/item/evidence table locks before mutable policy tables during
downgrade, matching this order.

Money execution extends that order with the canonical checkpoint before
project asset accounts and the shared nonce lane. No code may hold an account
lock and then attempt to acquire a checkpoint lock.

### 4. Freeze candidate membership at the cutoff

The planner admits only a wallet that, at or before `planning_cutoff_at`:

- belonged to the exact project and network;
- was allocated and active;
- had completed historical synchronization;
- requested the exact asset at an enrollment revision no newer than the pinned
  session revision;
- resolved through its wallet metadata to the same network.

The requested-asset revision is immutable creation-time enrollment provenance,
not a requirement that strands an existing wallet after an ordinary allowlist
rollout. The request edge itself must predate the cutoff; the session still
pins and revalidates the current execution revision.

The item copies the database-owned lowercase address and derivation path. The
fenced Go planner selects those values from the exact composite project/network
wallet relationship. Before insertion it proves the deposit address equals the
derived wallet address, the wallet metadata treasury equals the pinned signer
treasury, the derivation path is present, and the source is nonzero. Foreign
keys reject cross-project identity and the unique source-address lane
arbitrates replicas. Candidate pages are ordered by
deposit-wallet UUID and cursor advancement commits atomically with every item
in that page.

Retrying a partial page under the same live fence is idempotent. Once the final
page commits `planned`, the old lease is invalid and any further page call is
rejected. An item UUID is deterministically derived from the session and wallet
UUIDs. Native and token sessions serialize on the
normalized `(blockchain_id, source_address)` lane. A losing cross-asset page
records a terminal `address_lane_busy` item instead of silently omitting the
wallet.

Candidate, session, lease, and item timestamps come from PostgreSQL. The asset
request edge itself must predate the pinned cutoff; attaching an asset to an
older wallet after session creation does not add it to the frozen plan.

### 5. Planning control cannot move money

The migration-18 queue, claim, heartbeat, and candidate-page methods may create
or update only sessions and items. They must not:

- contact an RPC node or indexer;
- derive or load a private key;
- create a leg, fee hold, nonce allocation, signed intent, or broadcast attempt;
- enqueue or invoke a sender.

The migration-19 and migration-21 observers and the migration-20 and
migration-22 planners may additionally perform read-only RPC and append
immutable evidence. Migrations 20 and 22 may persist inert transaction shapes,
but no slice can reserve funds, allocate a nonce, load a key, sign, broadcast,
create a runnable task, or enqueue a sender. No observer or planner is composed
into an enabled worker.

### 6. Keep migrations declarative and workflow in Go

Migration 18 creates only `evm_sweep_sessions` and `evm_sweep_items`. It has no
PL/pgSQL workflow triggers and creates no leg, hold, nonce, signed-intent, or
broadcast table. Transient policy and lifecycle rules live in fenced Go
repository methods. PostgreSQL retains the constraints that arbitrate replicas:
foreign keys, project-scoped idempotency, one active session per asset, lease
shape checks, and one active source-address lane across native/token sessions.
The only session states are `queued`, `planning`, `planned`, and `failed`; the
only item states are `queued`, `skipped`, and `cancelled`. Observation amounts,
execution states, and retry/send evidence are deliberately absent.

Money-moving schema must not be added until the corresponding Go execution
repository, immutable evidence, recovery path, and concurrency tests can land
in the same release unit.

Migration 20 adds one append-only `evm_sweep_native_plans` table. SQL owns
identity, exact-integer bounds, fee-mode shape, arithmetic equality,
immutability, and first-writer uniqueness. Threshold interpretation, lower
balance selection, policy-drift detection, lifecycle decisions, and retry
behavior remain in fenced Go transactions. Migration 20 downgrade takes the
session/item/observation/plan locks first and refuses either enabled EVM sweep
capability or any retained plan evidence.

Migration 21 adds one append-only
`evm_sweep_erc20_balance_observations` table. SQL owns
item/network/asset/checkpoint/policy/block identity, uint256 bounds,
first-writer uniqueness, immutability, and guarded downgrade. The two canonical
projections, RPC ordering, drift/reorg checks, and replay policy remain in Go.

Migration 22 adds append-only `evm_sweep_erc20_plans` and
`evm_sweep_erc20_plan_legs` tables. SQL owns foreign keys, exact-integer bounds,
outcome/fee/leg shape checks, unique plan/ordinal/kind identities, dependency
referential integrity, immutability, and downgrade guards. Go owns lower-balance
selection, strict threshold/retain interpretation, whether there are zero, one,
or two legs, exact calldata construction, top-up shortfall, cross-leg quote
equality, aggregate-fee equality, and first-writer replay. No PL/pgSQL workflow
moves money.

Migration 23 adds only declarative plan-root fields and constraints. Every
native/ERC-20 plan has a positive per-item `plan_generation`; every fee-bearing
root records `fee_quote_started_at`, while no-fee roots require it to be null.
The old unique-per-item constraint becomes one unique plan per immutable
observation plus one unique `(item, generation)` pair. Go allocates the next
generation while holding the item row lock and owns expiry, replay, and current
generation selection. Existing rows are conservatively backfilled as generation
one with their fee quote beginning at `planned_at`. Exact-block observation
identity remains unchanged, so reading the same old block cannot create a fresh
observation timestamp. Downgrade refuses enabled capability or any retained
native/ERC-20 plan/leg evidence before restoring the migration-22 shape.

Migration 18 downgrade is intentionally guarded. It first locks capability and
planning tables to close check/drop races, then refuses while any EVM sweep
capability is enabled, any session is not `failed`, or any item is not
`skipped`/`cancelled`. Only a disabled and fully terminally drained planning
substrate may be removed.

### 7. Persist native observation evidence without creating spend authority

Migration 19 adds one append-only native-balance observation table. Its
foreign keys bind each row to the exact item/network, checkpoint, confirmation
policy version, and canonical block. It also snapshots the EIP-155 chain ID,
source address, block position/hash, provider label, both exact atomic
balances, and database observation time. A database trigger rejects update or
delete; downgrade refuses enabled EVM sweeping or retained evidence. Workflow
and retry decisions remain in Go rather than SQL.

`ObserveNativeBalance` performs a short database claim transaction, releases
all locks for the RPC calls, and then uses a second transaction to revalidate
and persist. The claim requires the session to remain `planned`, the item to
remain queued and under the same custody identity, historical synchronization
to be complete, current capability/policy/signer/runtime state to match, and
the live canonical checkpoint to be healthy. The reference block is:

- `next_position - required_confirmation_count` for a count policy;
- the checkpoint's exact safe position/hash for `safe_tag`; or
- the checkpoint's exact finalized position/hash for `finalized_tag`.

The locked checkpoint position/hash is the tag authority. A historical
`chain_blocks.finality` value is not: blocks are not rewritten merely because
a later scan moves the safe or finalized head beyond them. All-zero tag hashes
are invalid even though they are syntactically shaped like EVM hashes.

The database projection sums only confirmed transactions whose events are
canonical and confirmed/finalized, for the exact wallet, address, network, and
native asset at or below that reference position. Signed balance deltas and
fee effects both contribute. A promoted historical-indexer event may remain
without an authoritative `block_id`; its transaction position/hash and the
confirmation worker's canonical/finality decision are sufficient. This lets
historical synchronization contribute to sweeping without treating a public
indexer as live chain authority.

The admitted node must report the pinned EIP-155 chain ID and is queried with
`eth_getBalance` at the exact reference block hash using EIP-1898
`requireCanonical=true`. There is no height or `latest` fallback. Null,
negative, non-uint256, wrong-network, stale-checkpoint, reorged-block,
custody-drifted, policy-drifted, or projection-drifted observations fail
closed. Healthy checkpoint advancement is allowed when the claimed reference
block and all substantive evidence remain valid. The second transaction also
requires the current count/safe/finalized horizon to remain at or beyond the
claimed position, so a tag regression cannot preserve stale evidence merely
because its former block is still canonical.

The first evidence row for an item/block/policy version wins. An identical
retry replays that row even after an ordinary checkpoint-version increment or
provider failover; a different balance conflicts and cannot rewrite the first
provenance. Provider, network identity, and RPC client are passed as one typed
runtime binding, but that binding is not yet composed into an enabled worker.

These two balances are evidence ceilings only. Migration 19 creates no
threshold decision, skip, planned amount, leg, hold, nonce, signed intent, or
broadcast attempt. Migration 20 consumes an explicitly identified observation
and never plans more than the lower applicable balance.

### 8. Pin native decisions to policy and canonical fee evidence

`PlanNativeLeg` consumes one explicit balance-observation UUID; it never selects
"latest" evidence. It first revalidates the planned session, current
capability/runtime/signer/policy, custody identity, healthy checkpoint,
canonical observation block, and confirmed-effects projection. Its balance
ceiling is the lower of the immutable confirmed-effects and exact-hash node
balances. Zero and strict threshold equality produce deterministic skip
evidence without fee RPC.

A fee-bearing decision validates the pinned EIP-155 chain ID and reads the
header at the observation position, requiring the computed header hash to equal
the observation hash. It estimates the fixed one-wei source-to-treasury
transaction shape with `eth_estimateGas` using the EIP-1898
`{blockHash, requireCanonical: true}` selector; there is no `latest` or height
fallback. The canonical block position/hash and base fee, and the gas estimate
derived from that state, are therefore hash-bound.

Legacy gas-price and EIP-1559 priority-tip suggestions are different:
`SuggestGasPrice` and `SuggestGasTipCap` expose no historical block selector, so
they are current provider quotes. The policy prices the exact-hash gas estimate
with that current quote and configured caps. The durable block
position/hash/base-fee fields describe the canonical execution-state anchor;
they are not proof that the gas-price/tip quote existed at that historical
block. The row also stores the provider, gas limit, legacy or EIP-1559 envelope,
maximum fee, and the complete `sha256:` policy digest. Replay requires the
digest and exact arithmetic to match; policy drift conflicts instead of
silently reinterpreting evidence.

Planning uses PostgreSQL time, not an application clock. An observation is
eligible only while both its wall age and its distance from the current
canonical reference are within the asset policy. A current provider fee quote
is eligible only while its age, measured conservatively from a database sample
taken immediately before the quote RPC, is within policy. The default planning
bounds are a two-minute observation age, a 12-block reference gap, and a
15-second provider-quote age. Reviewed configuration may set observation age
from 15 seconds through 10 minutes, reference gap from 1 through 256 blocks,
and quote age from 1 through 60 seconds; quote age may not exceed observation
age. Global values may be overridden per asset. All normalized values are part
of sweep-policy digest schema v2, so drift fails closed.

The second transaction checks the pending quote against a fresh database time,
persists the root using database `planned_at`, resamples database time, and then
validates the retained row. An expired observation or quote returns
`ErrPlanningEvidenceExpired` without writing. A genuinely new exact-block
observation may produce the next immutable plan generation; the same
observation replays its first writer and cannot refresh either `observed_at` or
the quote timestamp. A new generation cannot move below the greatest planned
block position. A same-height canonical replacement is eligible only with a
different block identity and a greater checkpoint version. After a deeper
canonical-reference regression, planning therefore fails closed until the
checkpoint catches up to the former high-water mark; this is an intentional
liveness tradeoff. Once a newer generation exists, asking the planner for an
older generation returns stale without RPC. Old generations remain audit
evidence. Future execution
must lock the item and select the exact greatest generation under that lock;
it must never execute a caller-selected or unlocked `MAX(plan_generation)` row.

The second transaction repeats every material database check before the first
immutable row wins. A native transfer leaves the source-address lane queued for
the future reservation/execution stage; a skip atomically releases it. The
planner has no pending-nonce, key, signing, send, task, or API capability.
Before activation, the deployment database role must also deny direct inserts
into immutable sweep evidence tables except through the owning backend write
path; schema shape constraints alone do not prove Go policy provenance.

### 9. Bind ERC-20 token and native-gas decisions to one canonical observation

Migration 21 and `ObserveERC20Balances` use the same confirmation-policy
reference rules and two-transaction revalidation as native observation. The
database projects confirmed canonical token balance effects and confirmed
canonical native balance/fee effects for the exact wallet, address, and assets.
The admitted node returns `balanceOf(source)` and the source native balance at
the same block hash, both through EIP-1898 `requireCanonical=true`; there is no
height or `latest` fallback. The immutable row binds the token and native asset
IDs, contract/source addresses, chain ID, checkpoint/policy versions, canonical
block, provider, all four exact uint256 balances, and database observation time.
A deterministic first row per item/block/policy version wins; differing
evidence conflicts.

`PlanERC20Legs` consumes one explicit migration-21 observation and revalidates
it against current authority, checkpoint, canonical block, custody identity,
and both database projections. Token and native ceilings are independently the
lower of confirmed-effects and node balances. A zero token ceiling or
`token ceiling - retain <= minimum` writes deterministic skip evidence without
RPC and releases the address lane. Otherwise the planner builds exact 68-byte
`transfer(treasury, amount)` calldata and estimates its gas at the observation
hash.

The token fee envelope uses one current provider price/tip quote under the
shared outbound policy. If the native ceiling is below the token leg's maximum
fee, the planner adds a treasury-to-source native top-up whose value is exactly
`token maximum fee - native ceiling`, estimates that leg at the same canonical
hash, and reuses the same current quote. The token leg then depends on the
top-up leg; aggregate maximum fee is the sum of both transaction fees. Root and
leg IDs are deterministic and the root, legs, dependency, calldata/digest, fee
envelopes, and aggregate are persisted atomically. This is planning evidence
only: no hold, nonce, key, signature, task, or send authority exists.

### 10. Use fixed transaction shapes

A native sweep has one native leg from the deposit address to the treasury.

An ERC-20 sweep has either:

- one token-transfer leg from the deposit address to the treasury when the
  source already has enough native gas; or
- one treasury-to-source native gas-top-up leg followed by one dependent token
  transfer.

V1 does not add an automatic native-dust return after a token transfer. Every
leg uses exact decimal validation. Once signing starts, its asset, endpoints,
amount, order, and dependency never become mutable again.

### 11. Stage shared solvency and address ownership before signing

Migration 25 introduces one shared active-hold projection containing
withdrawal reservations and inert sweep fee reservations. Sweep admission,
later withdrawal admission, public available balances, and the future final
canonical send gate must consume that same projection while serializing on the
project native-asset account row. This closes both insertion orders: a sweep
cannot reserve fees already held by a withdrawal, and a later withdrawal cannot
spend fees held by a sweep.

A native sweep fee reservation is exactly the selected immutable native plan's
`maximum_fee_atomic`. An ERC-20 sweep fee reservation is exactly the selected
immutable plan root's persisted `aggregate_maximum_fee_atomic`; it is not
recomputed from mutable policy or caller-supplied leg values at reservation
time. For a two-leg top-up plan this single native-asset hold therefore freezes
the sum already proven by migration 22. The reservation transaction locks the
item, selects only its greatest plan generation, revalidates current authority
and evidence freshness, locks the project asset account, and persists that
exact amount.

In this pre-sign slice a sweep fee reservation has only `active` and `released`
states, with `active -> released` as its sole transition. There is no
`consumed` state or equivalent posting transition. Cancellation before signing
atomically releases the hold and every sweep-owned address claim; released
records are immutable audit evidence. Sweep principal remains an internal
custody movement and is neither reserved nor debited. Actual external network
fees will debit the native project asset account exactly once only after the
later canonical signed-attempt and posting provenance lands.

Migration 25 also introduces a shared pre-nonce address-lane owner. It
claim every distinct transaction source required by the selected immutable
plan, in normalized `(blockchain_id, address)` order, and arbitrate those claims
with nonterminal withdrawal ownership through one
`active_evm_address_lanes` projection. Both withdrawal and sweep admission must
lock and consult that projection under the same ordering contract. The claim
is ownership before nonce observation: this slice must not insert an EVM nonce
allocation, read or advance `evm_account_nonce_states.next_nonce`, load a key,
sign bytes, create a broadcast attempt, enqueue a sender, or contact a node for
sending.

### 12. Fail closed after uncertain signing or sending

The signed-execution migration must introduce sweep-specific immutable signed
intent, broadcast attempt, and reconciliation evidence while sharing the
network signer nonce lane with withdrawals. Nonce allocation, immutable signed
bytes and derived hash, protocol and signer identity, and a started broadcast
attempt must commit as canonical signed-attempt provenance before any external
send callback. Only that release unit may add an `active -> consumed` fee-hold
transition backed by an exact canonical fee posting. Until it lands, the
pre-sign repository must reject consume, sign, and send operations. Exact
persisted bytes are reused after ambiguity. V1 never re-signs an uncertain
transfer with a different nonce.

`operator_attention` is terminal and cannot be cleared by a raw status update.
Resolution requires a later explicit, audited protocol.

### 13. Keep enablement explicit

`EVM_SWEEP_ENABLED` defaults to `false`. Configuration is parsed during every
EVM startup, including disabled configurations, before EVM composition begins.
While execution gates remain incomplete, `Init` refuses two configurations
outright: `true` on mainnet (`refuseMainnetEVMConsolidation`), and `true`
without `EVM_CANONICAL_ENABLED`, since the lane observes confirmed balances and
settles against canonical ingestion. On testnet with canonical ingestion on,
the flag composes a real sweep worker and its tasks — no sweep API route exists
in any configuration. EVM asset capability remains false until every acceptance
gate below is complete. Mainnet values and policy digests require a reviewed
annex before activation.

Migrations 18-25 do not satisfy activation by themselves. Migration 24 denies
all sweep-evidence writes to the API and AdminForth identities and gives the
planner and reservation owner only a dormant `NOLOGIN` capability role with
exact column and function grants. PostgreSQL cannot prove that an allowed
write originated from a Go function: the future dedicated writer process and
its credential are an explicit trusted boundary. That credential must not be
available to the API, AdminForth, humans, or generic jobs, and every pooled
transaction must execute and verify `SET ROLE fiatless_sweep_writer`.

> **SUPERSEDED by migration 23 (2026-09-13). The paragraph above describes a
> design that was never built, and believing it cost the lane entirely.** No
> production code ever called `SET ROLE` (it appears only in
> `internal/testutil`); `bootstrap-db-roles.sh` REVOKEs every membership between
> the fiatless roles, so `fiatless_runtime` could not assume the capability role;
> the role is `NOLOGIN`, so nothing could connect as it either; and it held
> INSERT on one of seventeen `evm_sweep_*` tables and UPDATE on none, so even the
> intended design would have failed on the statement after the first insert. The
> result: with the lane switched on it raised `permission denied` every ten
> seconds while `/readyz` reported `money_lanes ok`, and no deployment ever swept.
>
> The separation is not being rebuilt, because it does not hold anything in:
> `fiatless_runtime` already has full DML on `withdrawals`, the ledger and
> `chain_effects`, so fencing only the sweep lane's own bookkeeping guards a door
> in a wall that is not there — while costing a `SET ROLE` in every sweep
> transaction whose omission is exactly the outage above. Migration 23 grants
> `fiatless_runtime` SELECT, INSERT and UPDATE on those tables and withholds
> DELETE, which is the part of the separation that is worth keeping: the lane
> appends evidence of what it did with money and never erases it.
Planning and reservation now have deterministic database-time
expire/re-observe/replan behavior and bounded observation/quote evidence.
Final send does not yet exist and therefore cannot revalidate those bounds.

Planning now checks source and treasury bytecode at the exact observation hash
with EIP-1898 `requireCanonical=true`; non-empty code, null responses, contract
accounts, and EIP-7702 delegation designators fail closed. ERC-20 transfer plans
also simulate the exact `transfer(treasury, amount)` call at that hash and accept
only the canonical 32-byte ABI `true`; empty, false, short, and malformed returns
fail closed. Transfer-plan replay repeats those admission calls and then opens a
final locked transaction to re-resolve authority, freshness, exact persisted
evidence, and the greatest plan generation, so provider latency cannot return a
plan invalidated while RPC was in flight. Deterministic skip replay remains
RPC-free.

Reservation repeats authority, checkpoint, freshness, greatest-generation,
account/delegation, and address-lane admission under the shared lock order,
then freezes the exact persisted native or aggregate ERC-20 fee maximum. The
future final-send gate must repeat the applicable checks. A confirmed gas
top-up changes source state, so execution must re-observe balances and
re-estimate/re-simulate the dependent token transfer before signing.
`MaximumTotalFeeAtomic` remains the reviewed per-leg policy ceiling; the ERC-20
reservation amount is frozen to the root's exact persisted
`aggregate_maximum_fee_atomic`, including both leg maxima for a top-up plan.
The mainnet annex must record both the per-leg ceiling and the resulting
aggregate exposure.

## Durable codes

The planning contract reserves these stable codes:

- `address_lane_busy`: another native/token session owns the source lane;
- `below_threshold`: canonical spendable amount is below policy;
- `zero_balance`: no canonical amount is available;
- `history_incomplete`: defensive recovery evidence only; normal selection
  excludes the wallet;
- `planning_policy_drift`: authoritative project, pinned revision, signer,
  capability, treasury, or runtime state changed;
- `planning_attempts_exhausted`: the final planning lease expired;
- `lease_lost`: owner, fence, or database-time lease no longer matches.

Planning control emits `address_lane_busy` on an item and
`planning_policy_drift`/`planning_attempts_exhausted` on a session. The native
and ERC-20 leg planners append immutable `zero_balance` or `below_threshold`
evidence and atomically mark that item skipped; transfer plans leave the item
queued for a future reservation/execution stage. Observation/planning RPC,
stale-evidence, conflict, policy-unavailable, and checkpoint-unavailable errors
are Go errors rather than persisted failure codes.

## Migration and release sequence

1. Migration 18: planning-only sessions and wallet items with declarative
   identity, lease-shape, idempotency, and active-lane constraints.
2. Go planning control: transactional command admission, fenced claim,
   non-shortening heartbeat, cutoff/keyset enrollment, durable `planned`
   handoff, drift/exhaustion finalization, and atomic partial-page retry.
3. Migration 19 plus the Go native observer: append-only exact-hash
   database/node balance evidence only; no spend authority.
4. Migration 20 plus the Go native planner: strict threshold/retain decisions,
   exact-hash header/base-fee/gas evidence, one current provider price/tip
   quote, complete policy digest, and immutable native transaction shape; no
   spend authority.
5. Migration 21 plus the Go ERC-20 observer: append-only token and source-native
   database/node balance evidence at one exact canonical hash; no spend
   authority.
6. Migration 22 plus the Go ERC-20 planner: strict token threshold/retain
   decisions, exact calldata, exact-hash gas estimates, one current quote shared
   across dependent legs, optional exact-shortfall top-up, aggregate fee
   evidence, and immutable one- or two-leg shapes; no spend authority.
7. Migration 23 plus both Go planners: database-time observation/quote expiry,
   policy-pinned wall-age and block-gap bounds, same-block anti-laundering,
   immutable per-item plan generations, and serialized generation allocation;
   exact-hash code/delegation and ERC-20 ABI-true admission, plus post-RPC locked
   replay revalidation; no spend authority.
8. Migration 24: fixed schema-owner/runtime/AdminForth/dormant-writer
   identities, closed global and per-schema default ACLs, exact writer columns,
   and fail-closed disabled/drained cutover; no runnable writer deployment.
9. Migration 25 plus its Go repository: inert `active -> released` native-fee
   holds, exact ERC-20 aggregate holds, shared pre-nonce address ownership,
   bidirectional withdrawal/sweep solvency, and atomic cancel-before-sign; no
   nonce allocation, key, signature, send, posting, or hold consumption.
10. Migration 26 plus its Go repository: custody-bound signer resolution,
   shared withdrawal/sweep nonce allocation, immutable signed bytes/hash and
   protocol identity, and one durable `started` attempt before any possible
   send; no callback, broadcast outcome, hold consumption, or settlement.
11. Migration 27 plus its Go owner: checkpoint-ordered final-send callback,
   accepted/rejected/ambiguous evidence, expired-attempt recovery, and
   exact-byte-only reconciliation; still disabled and uncomposed.
12. ERC-20 gas top-up and dependent transfer execution.
13. Sweep-owned canonical accounting, fee settlement, and reorg reversal.
14. Admin/API projection, metrics, alerts, backup/restore drill, soak, canary,
   and reviewed mainnet annex.

## Acceptance gates

Sweeping remains disabled until tests prove at least:

- two replicas cannot own the same lease or source lane;
- stale fences cannot change cursor, legs, holds, or execution state;
- a failed page cannot commit either its item inserts or its cursor update;
- replica-local policy mismatch and transient checkpoint unavailability cannot
  terminalize or partially advance planning;
- migration downgrade refuses enabled/nonterminal state and succeeds only
  after a fully terminal drain;
- crash/replay cannot duplicate items, holds, nonces, or sends;
- current capability, signer, allowlist, checkpoint, and native gas asset are
  revalidated immediately before reservation and send;
- every fee-bearing plan binds its header/base fee and transaction-shape gas
  estimate to the explicit observation block hash, records its current provider
  price/tip quote under a complete fee-policy digest, and cannot replay after
  policy drift;
- an ERC-20 two-leg plan reuses one quote, makes the token transfer depend on
  the gas top-up, and proves aggregate maximum fee equals the sum of leg maxima;
- every admitted EVM provider fixture proves exact-hash ERC-20 gas estimation
  succeeds when the source lacks native gas because fee fields are deliberately
  omitted, while still rejecting a token balance or call that would revert;
- exact-hash planning fixtures reject null/non-empty account code, EIP-7702
  delegation designators, ABI `false`, empty/no-return, short, and malformed
  ERC-20 results; a confirmed top-up still must trigger token re-observation,
  re-estimation, and re-simulation before signing;
- planning rejects observations beyond either database wall age or canonical
  block gap, rejects slow/retained current quotes, preserves same-block
  observation age, and serializes one immutable next generation per genuinely
  new observation;
- reservation and final send enforce reviewed maximum ages for canonical
  balance/header/gas evidence and the non-historical provider price/tip quote;
- execution locks the item and consumes only its exact greatest immutable plan
  generation, never an older caller-selected generation;
- the planning-time account-code/delegation policy is repeated for every source
  and treasury at reservation and final-send canonical state; unsupported
  contract accounts or EIP-7702 delegation fail closed;
- API, AdminForth, PUBLIC, humans, and generic jobs cannot insert immutable
  sweep evidence; the dedicated writer credential is isolated, uses explicit
  `SET ROLE` per pooled transaction, and its exact grants/negative ACL tests
  match the reviewed Go owner;
- withdrawals and sweeps cannot oversubscribe in either insertion order;
- pre-sign fee holds permit only `active -> released`, cannot be consumed, and
  cancel atomically releases every related hold and address claim;
- a native hold equals the selected native plan's `maximum_fee_atomic`, and an
  ERC-20 hold equals the selected root's exact persisted
  `aggregate_maximum_fee_atomic` without recomputation;
- shared address ownership excludes withdrawals and sweeps for every planned
  transaction source before nonce allocation, while the pre-sign slice cannot
  allocate or advance a nonce;
- consume, sign, and send remain structurally unavailable until canonical
  signed bytes/hash, signer/protocol identity, nonce allocation, started-attempt
  evidence, posting provenance, and recovery land together;
- final send sees all active holds after account-lock waits;
- native and ERC-20 happy paths settle from canonical evidence;
- ambiguous sends retain exact bytes, holds, nonce ownership, and recovery;
- reorgs reverse project effects exactly once;
- every mainnet configuration value has an owner, rationale, evidence, and
  rollback instruction in the approved annex.

## Verified implementation checkpoint — 2026-07-23

Migrations 24 and 25 and their Go owners are implemented and verified as an
inert pre-sign boundary.

- The schema-owner, runtime, AdminForth, and `NOLOGIN` sweep-writer identities
  have closed default ACLs. API, AdminForth, PUBLIC, and generic runtime roles
  cannot write sweep evidence. Reservation and cancellation work under the
  exact writer role, including its guarded account-row lock ticket.
- Native reservations freeze the selected greatest plan's exact maximum fee.
  ERC-20 reservations freeze the selected greatest root's exact aggregate
  maximum fee, including a planned treasury top-up. Reservation replay is
  durable and RPC-free, including after cancellation; changed token,
  observation, or actor evidence conflicts.
- Withdrawal and sweep holds share one account lock and one active-hold
  projection. Both sequential insertion orders and a concurrent mixed
  withdrawal-versus-sweep race prove that jointly insolvent holds cannot both
  commit.
- Withdrawal and sweep preparation share one normalized pre-nonce address-lane
  projection. Native sources, ERC-20 sources, and treasury top-up sources
  exclude competing withdrawal ownership in both directions.
- Cancellation releases every hold and lane atomically. Deferred database
  checks bind reserved items to active holds, freeze plan/leg evidence, enforce
  terminal immutability and cross-row cancellation chronology, and serialize
  plan-generation races on the session row.
- Downgrade refuses enabled capability, active or released reservation
  evidence, reserved items, or cancellation evidence, and restores the exact
  pre-25 withdrawal/account guards and ACL boundary before older migrations
  unwind.

Evidence on the final checkpoint tree:

- every `TestEVMSweep*` repository test passed on PostgreSQL 18;
- reservation, cancellation, freshness-lock, migration-25, and mixed-solvency
  tests passed under the Go race detector;
- `go test -p 1 ./... -count=1` and `go vet -p=1 ./...` passed;
- AdminForth typecheck, 22 tests, and the production bundle passed;
- `git diff --check` passed;
- GitNexus reports the inherited full worktree as CRITICAL at 410 indexed
  symbols, 61 tracked files, and 52 affected flows. This is scope evidence, not
  release approval.

This checkpoint cannot move money. `EVM_SWEEP_ENABLED=true` must continue to
fail startup, all EIP-155 sweep capabilities must remain false, and no sweep
task or API route may be composed. The next gate is sweep-specific signed
execution and recovery; canonical accounting/reorg, operations, funded
testnets, canary, and the reviewed mainnet annex remain mandatory afterward.

## Verified signed-preparation checkpoint — 2026-07-25

Migration 26 and its Go owner are implemented and verified as a signed but
uncomposed preparation boundary.

- A custody-bound source signer resolver verifies the project/network wallet,
  derivation path, derived address, signer binding, and immutable destination.
- Withdrawals and sweeps share the same normalized account nonce state and
  serialize allocation under the source-address lane. Cross-family concurrency
  tests prove that both owners cannot allocate the same nonce.
- Preparation reuses the approved outbound `NetworkPolicy` and
  `BuildSignedTransaction` path. Native and one-leg ERC-20 fixtures cover
  legacy and EIP-1559 envelopes, and persisted bytes are cryptographically
  reverified against their hash, sender, nonce, chain ID, destination, value or
  calldata, gas, and fee limits.
- The exact signed bytes, transaction hash, protocol identity, custody key
  references, nonce allocation, and one `started` broadcast attempt commit
  atomically before any possible send.
- Immediately before nonce allocation, the owner revalidates the session,
  item, execution lease and fence, active fee hold, greatest plan generation,
  observation and quote freshness, canonical checkpoint version and reference
  block identity, custody, signer address/path, and pending-nonce observation.
- Cancellation rejects every item with nonce, signed-intent, or attempt
  evidence. An unsigned cancellation releases its fee hold and address lane
  atomically. A deferred ERC-20 top-up dependency cannot starve later eligible
  native or one-leg ERC-20 work.
- Runtime-role ACL, direct-writer adversarial, replay, tamper, downgrade,
  migration round-trip, concurrency, and race suites pass. The retained SQL
  lifecycle guards are intentional: removing them would let the dedicated
  writer credential forge lease, fence, nonce, reconciliation, or send
  authority through raw SQL.

This checkpoint proves preparation only. Migration 26 exposes no sender
callback and cannot classify acceptance, rejection, or ambiguity, recover an
expired started attempt, consume a hold, post a fee, or settle a sweep.
`EVM_SWEEP_ENABLED=true` therefore continues to fail startup, no production
worker or route is composed, and all EIP-155 sweep capabilities remain false.
Migration 27 broadcast/recovery, canonical settlement/accounting/reorg,
approved KMS/HSM custody, operations evidence, funded testnets, canary, and the
reviewed mainnet annex remain release gates.

## Verified native-settlement checkpoint — 2026-07-25

Migration 28 and its Go owner implement canonical settlement for the native
sweep leg. The full backend suite is green.

- A durable `evm_sweep_transaction_links` row binds one leg to the canonical
  transaction carrying its immutable signed hash. Its insert guard refuses any
  hash that is not the signed intent's, any execution that is not `broadcast`,
  and any transaction that is not canonical. The row is append-only.
- Confirmation ownership is now the union of ordinary deposit-wallet custody and
  the counterparty addresses named by an exact sweep link. The two branches are
  disjoint by construction — one requires `chain_effects.wallet_id`, the other
  its absence — so no non-sweep transaction changes behaviour and no effect can
  be claimed by two projects. Without this the treasury credit was silently
  dropped, because the treasury is a signer address and never a deposit wallet,
  and a confirmed sweep would have reduced the project ledger by its own
  principal.
- Settlement makes no node request. It links at `detected`/`confirming` so
  ingestion can admit the treasury side, and only settles once the shared
  confirmation runtime has confirmed the transaction with a known outcome, an
  exact fee, a confirmed time, and the admitted source as sender.
- The fee hold gains `active -> consumed`, permitted only against an exact
  native-fee debit posted on that hold's own account for no more than the frozen
  maximum. Settlement never posts the fee itself: canonical ingestion writes it,
  and settlement waits for that posting rather than trusting a confirmed flag.
- The accounting equation is proven end to end through the real canonical writer
  and confirmation worker: principal debit and credit cancel exactly, the network
  fee debits exactly once, and project net movement equals minus the actual
  confirmed fee.
- Three commit-time barriers learned the settled shape: broadcast-state
  consistency, execution-parent consistency, and reservation consistency. The
  downgrade restores all four prior definitions verbatim and refuses while any
  link, consumed hold, or settled leg exists.

This checkpoint does not activate sweeping. `EVM_SWEEP_ENABLED=true` is still
refused on mainnet, and refused anywhere without `EVM_CANONICAL_ENABLED`; see
item 13 above for what the flag does where it is not refused. The remaining
gates are a canonical reorg contract for a settled sweep
(an orphaned inclusion must fence its accounts and reverse its exact postings),
ERC-20 gas-top-up settlement, task composition, and the operational and mainnet
annex gates listed above.

## Verified canonical-reorg checkpoint — 2026-07-26

Migration 30 and its owner close the reorg gate named above.

The money half needed no new mechanism, and finding that out changed the design.
A sweep's principal and fee postings are chain-effect derived, so the existing
`ReverseReorgTx` already reverses them exactly and `materializeConfirmedEffects`
already re-applies them through a reversal-of-reversal when the transaction
returns. Duplicating that as sweep-specific settlement reversal would have
created a second, divergent path over the same postings. What genuinely had no
owner was the sweep *state machine*: without this work an orphaned sweep would
have kept its leg `settled`, its fee hold `consumed`, and its nonce `confirmed`,
describing a transaction no longer on the chain.

- A settled leg gains exactly one non-terminal successor, `reorg_pending`, and
  the database permits `settled -> reorg_pending` only while an open case
  exists, and `reorg_pending -> settled` only once that case has observed the
  transaction reappear. Application code alone cannot re-open a settled sweep.
- Cases are generation-numbered per leg, at most one unresolved at a time, and
  every field of the orphaned evidence — hash, addresses, former inclusion block
  and position, the settlement link, the fee hold — is validated against the
  rows it claims to describe and then immutable.
- Account fences freeze the swept asset's account, and the native account too
  when the fee is paid in a different asset. Thawing happens only on resolution
  and only for accounts no other unresolved case still owns, including outbound
  withdrawal reorg cases, so two overlapping reorgs cannot unfence each other.
- The two commit-time barriers learned `reorg_pending` by treating it as the
  settled shape, and additionally couple the two facts: a leg is `settled` only
  while no case disputes it, and `reorg_pending` only while one does.
- Reappearance resolves the case automatically only when the transaction is the
  same in every respect that mattered when it settled. Anything else parks it.
  A receipt outcome is immutable once known, so most divergences cannot arise
  from the current ingestion path; the classifier is exhaustive anyway and is
  covered by its own unit test, because it is the last check before an automated
  path re-settles money.
- A case whose transaction never returns is escalated to `operator_attention`
  after a bounded window rather than fencing the balance forever with nothing
  raised. Escalation deliberately does not thaw: the value's whereabouts are
  still unproven, so it raises the alarm and leaves the decision to a human.
- `operator_attention` is absorbing for both the case and the leg. No worker
  moves either out of it.

Proven end to end against a real database through the production settlement and
confirmation runtimes: a settled sweep whose transaction is orphaned ends with
its leg `reorg_pending`, its accounts frozen and fenced, and zero residual
balance effect; the exact same transaction returning restores both the state
machine and the ledger net (minus the confirmed fee) with no human action; a
replayed rewind is a no-op rather than a second case; and a case that never
reappears escalates once, idempotently, without releasing the fence.

## Migration 33 — the ERC-20 gas top-up leg becomes executable

Planning has always been able to emit a two-leg ERC-20 sweep: when the deposit
wallet holds too little native gas to pay for its own token transfer, leg 0 tops
it up from the treasury and leg 1 moves the token. Execution could never run one.
`ClaimPreparation` refused a two-leg plan outright with `ErrDependentTopUpDeferred`
and the worker turned that into `return nil`, so such an item was **never swept,
silently**, while its fee hold stayed active forever. That is the gap this unit
closes, and it is larger than "settlement": the lane was unimplemented end to end
downstream of planning.

Three shipped schema rules stood in the way. Each was a real safety property, so
each was re-expressed rather than removed.

**The kind domain.** `evm_sweep_leg_executions.kind` admitted only
`native_transfer` and `token_transfer`. A top-up is neither: it belongs to an
ERC-20 plan but moves native value. `gas_top_up` joins the domain.

**The direction pin.** `fk_evm_sweep_leg_executions_erc20_plan` bound every
ERC-20 execution to (source = plan source, destination = plan treasury). A top-up
runs the opposite way — the treasury pays the deposit wallet — so under that key
it was literally unrepresentable. A foreign key cannot branch on a column, so the
address pairing moved into the insert guard, which can; every other identity
column the key carried stayed in it.

**Leg ordering, now enforced by the database.** A `token_transfer` execution
cannot be inserted until its `gas_top_up` execution is `settled`. Anything weaker
would sign a transaction the source cannot pay for: it reverts, the fee is spent,
and nothing is swept. The ordering lives in the schema rather than in worker
sequencing because a worker restart must not be able to skip it.

**The fee hold had to be re-modelled.** Migration 28 assumed one hold consumed by
exactly one fee posting. That is true of a one-leg sweep and false of a two-leg
one: the hold covers the *aggregate* of both legs' fees, so the first leg to
settle must not consume it. Holds now fan out into `evm_sweep_fee_settlements`,
one immutable row per leg bound to the exact posting canonical ingestion wrote,
with the aggregate ceiling enforced on insert. The hold is consumed exactly when
every leg the plan called for has charged its fee — a commit-time barrier
enforces both directions, so consuming early (releasing money the remaining leg
must spend) and never consuming (holding the balance down forever) are both
refused.

Two corrections the tests forced, recorded because both would have been silent:

- The settlement amount was first declared `NUMERIC(78,0)`. Postings carry
  **decimal**, not atomic, amounts; that scale truncated a fee to zero and would
  have let a hold close having charged nothing. It is unconstrained `NUMERIC`,
  matching the hold and the posting it mirrors.
- The completeness rule first counted legs in status `settled`. A reorg moves a
  settled leg back out, which would have demanded that a consumed hold
  un-consume itself — forbidden by terminal immutability, and wrong regardless,
  because the fee really was paid. It counts immutable fee-settlement evidence
  instead.

The downgrade refuses while any top-up execution or fee settlement exists, and
takes its locks session-first to match migrations 27, 28 and 30.

### Executing the top-up: a second signer enters the sweep lane

Every sweep leg before this one was signed by the customer's own deposit wallet.
A gas top-up is signed by the **treasury**, and that single fact is what made the
change large: `SourceSignerIdentity` was built entirely from a deposit-wallet
custody row, and nothing downstream could tell the two apart.

`SourceSignerIdentity` now carries a `Role`. Its zero value is deliberately
invalid — had `""` meant "deposit wallet", every construction site that was not
updated would have kept working and looking correct, and the distinction would
have silently never fired. Making it invalid turned that into a compile-and-run
failure at each site, which is how all three were found.

The role is bound to an address in exactly one place, `executionCustodyRow.identity`,
because nothing downstream can check it: the resolver only proves "the key at this
index derives to this address", which is equally true of the treasury and of a
deposit wallet. The treasury's wallet row is read from the database (outer-joined,
and required only for a top-up) rather than assumed to be index 0 — hardcoding it
would sign correctly and then attribute a treasury spend to a customer's wallet
identity forever.

The signing request recomputes rather than trusts. The top-up's amount must equal
the shortfall re-derived from the sibling token leg's own maximum fee, so a
tampered `value_atomic` cannot drain the treasury into a deposit wallet; the two
legs' maximum fees must sum to the plan aggregate, which is what was actually
held; and `AssetContract` must be nil, because a non-nil contract makes the
builder rewrite the recipient to the token contract and zero the value — burning
gas, delivering no wei, and producing a transaction every downstream verifier
would still accept.

Two ordering holes were closed. The claim query gained an arm for "top-up settled,
token leg not yet created" — without it the item matched nothing after the top-up
settled and the sweep was abandoned with treasury funds already sitting in a
customer's wallet. And because migration 33 orders the legs only at INSERT, the
claim path re-asserts the top-up is still `settled` before re-leasing an existing
token-leg row: a reorg can move a settled top-up back out, and re-leasing would
sign a transfer the source can no longer pay for.

**Nonce safety, checked rather than assumed.** The treasury's nonce is also
allocated by the EVM withdrawal lane. Both lanes converge on the same
`evm_account_nonce_states` row for a given (blockchain, address) — the differing
candidate ids are decoys, since both upserts end in `ON CONFLICT ... RETURNING`.
Concurrent allocation is safe: three serialization points take a row lock on that
one state row, and the cross-family guard makes concurrent non-terminal
allocations in both families structurally impossible rather than merely
serialized. Nothing in the nonce path needed to change.

**A liveness cost, recorded deliberately.** A two-leg reservation claims the
treasury's address lane, and the withdrawal claim query skips any withdrawal whose
signer address has an active lane. So while a gas top-up is in flight, EVM
withdrawals on that chain stall — and stall *silently*, because the worker
receives "no work" rather than an error. The lane was already claimed at
reservation time before this change; what the top-up lane adds is duration,
turning it from a transient into minutes. This is a liveness bug, not a
correctness one, and it is on the list before sweeping is enabled.

**Still open in this unit:** an end-to-end two-leg accounting proof driven through
the real canonical writer and confirmation runtime. The one-leg path has that
proof; the fee fan-out has direct database-rule coverage; the two-leg composition
does not yet have a single test that runs both legs to settled and asserts the
hold closes exactly once.

## Migrations 34-35 — the sweep lane admits a second chain

### What was decided NOT to do, and why that was the valuable part

The obvious plan was to rename all 17 `evm_sweep_*` tables and restructure the
item↔execution relationship so one transaction could cover many items. Both were
dropped after survey, and the reasons are worth recording because they are not
matters of taste.

**The rename carried three silent-money traps.** Migration 23 `DISABLE`s and
`ENABLE`s `evm_sweep_native_plans_immutable` *by name*, so a rename breaks
migration 23 on a fresh apply. `"evm_sweep_canonical_reorg"` is persisted into
`project_asset_accounts.status_reason_code` and read back as the *thaw-ownership
test* — renaming it makes every reorg-frozen account permanently unthawable,
with the thaw loop simply `continue`-ing. Signer key references
(`evm-deposit-wallet-v1`) are persisted and byte-compared on broadcast recovery,
so a rename strands in-flight signed intents forever. And the CI job pins the
withdrawal-vs-sweep double-spend serialization tests by name regex, where
`go test -run` matching nothing exits 0. The names were never the problem;
`admin:sweep` and the `fiatless_sweep_writer` role were already chain-neutral.

**The restructure is Bitcoin-only.** The deciding evidence is a sequencing fact:
only EVM and Tron have a canonical Source and Decoder, so Solana, XRPL and
Bitcoin produce no `chain_effects` and cannot settle a sweep at all. Tron, the
only chain that can sweep near-term, is protocol-incapable of batching —
`Tron.proto` carries the comment "only support size = 1" on a transaction's
contract list. One item, one transaction, N ordered legs is exactly what the
schema already encodes, and migration 33's N-legs-one-hold fan-out is precisely
what TRC-20 needs. Bitcoin's *withdrawal* already spends every deposit UTXO in
one transaction, so BTC sweeping is fee optimisation rather than a requirement.
It is deferred until someone funds that decision.

### Migration 34 — planning accepts a non-EVM fee model

`fee_mode` becomes the discriminator, gaining `tron_resource`. No column is
added, deliberately: migration 24 grants INSERT *per column*, so a new column
would be missing from five explicit grant lists and every insert would fail with
42501, blamed on the wrong thing.

The `none`/`legacy`/`eip1559` arms of both fee-shape CHECKs are restated
byte-for-byte; only a fourth arm is new, requiring `gas_limit = 0`, all three
price columns 0, and `maximum_fee_atomic > 0`. Every fee column stays NOT NULL
with "not applicable" represented as 0 — never NULL, because
`ck_evm_sweep_native_plans_outcome`'s conservation identity
(`balance_ceiling = retain + maximum_fee + amount`) would then evaluate to NULL,
and PostgreSQL treats a NULL CHECK as *satisfied*. A plan whose amount did not
account for its own fee would be accepted, permanently, into an immutable table.

That outcome constraint is the one thing migration 34 deliberately does not
touch: its transfer arm keys on `fee_mode <> 'none'`, so a new mode satisfies it
unchanged. Migration 23's `ck_..._fee_quote_started_at` independently
re-enumerated the EVM modes, and widening only migration 20 would still refuse
every Tron plan — with an error naming the fee-quote *timestamp*. It is now a
negative predicate so the two lists cannot drift again.

Twelve address CHECKs across six tables become a union of accepted shapes rather
than being relaxed, because the burn-address exclusions live inside the same
CHECK expression as the format assertion and a careless edit deletes them too.
`eip155_chain_id` becomes nullable on four tables — but `CHECK (> 0)` is
satisfied by NULL, so a new constraint trigger asserts the pairing both ways: an
EVM row must carry it, a non-EVM row must not.

### Migration 35 — the signing lane admits a non-EVM protocol

Tron has no nonce; its replay protection is a reference block plus an expiration
in the signed bytes. The tempting move is to drop the allocation row for Tron.
That is rejected twice over. `evm_sweep_signed_transaction_intents.evm_sweep_nonce_allocation_id`
must stay NOT NULL, because `assert_evm_sweep_broadcast_state_consistency`
reaches the intent through an INNER JOIN on it and then `IF NOT FOUND THEN
RETURN` — a NULL makes the barrier exit *successfully having enforced nothing*,
so a leg could reach `settled` with no proof it ever reached a chain. And
`has_nonce_allocation` must keep meaning "an allocation exists": retargeting it
at signed intents moves the barrier later and re-opens the reclaim path for an
EVM execution that has already burned a nonce.

So the row stays on every chain and only `nonce` becomes nullable-by-protocol,
gated by a CHECK that requires it exactly when the address shape has one. What
the row still does on a nonce-less chain is the part that matters: it is the
**address lane**, and `uq_..._one_nonterminal` is what stops two sweeps signing
from one treasury. Tron needs that more than EVM, not less — two Tron
transactions from one address with different reference blocks are both valid and
both can land.

One detail the survey missed and implementation found: the allocator must still
advance the nonce-state `version` for Tron even though it leaves `next_nonce`
alone, because `uq_..._fence UNIQUE (nonce_state_id, allocation_fencing_token)`
derives the fence from `version + 1`. Leaving version untouched would make the
second allocation on an address collide with the terminalised first.

**A bug caught in this migration's own review.** The first draft's
`CREATE OR REPLACE` of the signed-intent guard restated only the allocation half
and would have silently deleted the stale/expired/non-signing worker fence. A
`CREATE OR REPLACE FUNCTION` replaces the whole body. The down migration is now
generated by extracting the original bodies verbatim from migrations 8 and 26
rather than retyping them, and tests assert both restated functions still carry
every guard by name.

**Also fixed: two case-folding bugs on money predicates.** The confirmation
worker owned treasury-side effects via `lower(btrim(effect.address)) IN (...)`,
and the address-lane view registered a withdrawal's lane at
`lower(signer.main_address)`. EVM ingests with `AddressCaseInsensitive` so both
were no-ops there; Tron ingests with `AddressExact` because base58check is
case-sensitive. Folded, a Tron address can never match — the treasury credit
would be silently dropped, and the withdrawal-versus-sweep mutex would silently
not mutex.

**Still required before Tron can sweep:** migration 36 (the `expired_unsent`
terminal exit and the Tron intent sidecar), the Go namespace-parameterisation of
ten hard-scoped queries and the address validators, the Tron sweep worker, and
`TRON_SWEEP_ENABLED` defaulting off. Migration 35 must not be enabled without
36: there is no `signing -> queued` transition, so the first Tron sweep that
expired unincluded would wedge its fee hold `active` forever — and
`active_project_asset_holds` feeds both the customer available-balance
projection and the outbound solvency gate, so every wedged sweep would
permanently and invisibly shrink the treasury's withdrawable balance.

Sweeping still does not activate. `EVM_SWEEP_ENABLED=true` continues to fail
startup. The remaining gates are ERC-20 gas-top-up settlement, task composition,
and the operational and mainnet annex gates listed above.

## Consequences

Planning control, native/ERC-20 observations, bounded immutable plan
generations, native/ERC-20 skip/leg evidence, and pre-sign holds/lanes are
independently deployable and testable but intentionally inert.
The migrations retain durable identity, concurrency, immutability,
exact-number, per-row shape, and audit invariants; readable fenced Go
transactions own changing business policy and cross-row dependent-leg
invariants. Workers must still obey the pinned cutoff, revision, signer,
fencing token, checkpoint, evidence freshness, and lock order. Signed
preparation is now proven, but broadcast recovery, canonical hold consumption,
settlement, reorg recovery, and aggregate money invariants remain
database-backed work for later release units.
