# ADR 0010 — The sweep lane becomes chain-neutral

Status: accepted (schema and read path), incomplete (node adapters)
Supersedes nothing. Extends ADR 0007 (durable EVM sweeping) and ADR 0008
(chain-neutral canonical ingestion).

> **The migration numbers in this ADR are pre-v1 and no longer resolve.** G0
> replaced the audited stream with a compact baseline, so nothing in
> `application/backend/migrations` carries these numbers any more. They are kept
> rather than renumbered because this record describes what was decided against
> the schema of its day, and rewriting the numbers would falsify that. Read them
> as history; for the current schema, read the baseline itself. The in-tree pin
> guard enforces only in-range references, so it does not and cannot flag these.

## Context

ADR 0008 made canonical *ingestion* chain-neutral: adding a chain means writing a
Source and a Decoder. Sweeping did not follow. Every sweep table was named
`evm_sweep_*`, every planning CHECK admitted only `0x`-shaped addresses and
EIP-155 fee modes, and nine Go queries carried
`runtime.namespace = 'eip155'` inline.

A rename of those 17 tables was proposed and **dropped**, on evidence: three of
the renames would have silently moved money. The tables keep their names. What
changed is what they accept.

## Decision

### 1. The schema accepts a second family (migrations 34, 35, 36)

- **34** — planning. `fee_mode` gains `tron_resource`; twelve address CHECKs
  become unions of accepted shapes; `eip155_chain_id` becomes nullable on four
  tables, paired to the runtime namespace by
  `assert_sweep_chain_identity_pairing()` because **a CHECK constraint is
  satisfied by NULL** and dropping NOT NULL alone would have let an EVM plan
  silently lose its replay fence.
- **35** — signing. `evm_sweep_nonce_allocations.nonce` becomes nullable, with
  `ck_..._nonce_by_shape` binding *both* directions: an EVM address requires a
  nonce, a non-EVM address forbids one. The address-lane view stops folding case
  unconditionally.
- **36** — the terminal exit. See below.
- **37** — three shapes 34 and 36 missed, found by re-sweeping every `^0x`
  literal in the schema rather than by a test, because all three are refusals on
  a path no EVM test exercises differently. Both observation tables' `block_hash`
  (a balance observation is the *first* durable row a sweep writes, so the lane
  failed at step one), and `acquire_evm_address_lane_lock` — the worst of the
  three, because it is the **mutex** between a withdrawal and a sweep on one
  address. It refused any non-`0x` address *and* any mixed-case one, so a Tron
  address failed both tests; migration 35 had fixed the companion view and left
  the function, so the two halves of the mutex disagreed.

  Its advisory-lock key is deliberately **byte-identical** to migration 25's. An
  advisory lock is a mutex only between callers computing the same key, so
  changing the derivation would mean that during a rolling deploy an old and a new
  replica take different locks on the same address and neither blocks the other —
  brief, silent, and two signers on one address. `TestTheLaneLockKeyNeverChanges`
  pins it character-for-character.

  Also recorded while doing this: the lane mutex is **asymmetric**. The sweep side
  takes the lock and checks the view (which includes withdrawal-owned lanes); the
  withdrawal reservation validator takes no lock at all. That is pre-existing EVM
  behaviour, not introduced here, and deliberately not changed here — which side
  holds the mutex is a separate decision with its own deploy sequencing. It needs
  settling before the funded testnet soak.

### 1a. Hashes are 0x-prefixed on every chain — a correction

Migrations 34, 36 and 37 first shipped a **wrong premise**: that Tron hashes are
bare 64-hex, so every hash CHECK needed a shape union. Tron's RPC does return
bare ids, which is what made it plausible. But this deployment normalizes them:
`internal/chainsync/tron/rpc_source.go` prefixes both the block hash and the
transaction hash with `0x` before either reaches the database, and
`internal/tronoutbound/builder.go` has shipped Tron withdrawals against the
`0x`-only CHECK on `signed_transaction_intents.tx_hash` since migration 32.

The unions were therefore not redundant but **harmful**: they admit a second
spelling of one identity, and a row stored bare could never join `chain_blocks` or
`chain_transactions`, which hold only the prefixed form. A settlement that cannot
find its own transaction is precisely what the evidence chain exists to prevent.

The fatal instance was in migration 36 itself:
`tron_sweep_transaction_intents.transaction_hash` was CHECKed for bare hex while
`validate_new_tron_sweep_transaction_intent` compares that same column to the
intent's `0x`-prefixed hash. The two rules were **mutually unsatisfiable** — no
sidecar row could ever be inserted, and since clause 2 of the no-send proof reads
that row, `expired_unsent` would have been permanently unreachable. The exit added
to fix a wedged fee hold would itself have wedged.

All three migrations were corrected in place (they are unreleased).
`TestSweepHashesStayOnOneSpelling` now asserts the *absence* of a bare-hex arm on
six columns, and `TestTheSidecarHashAgreesWithItsOwnTrigger` pins the sidecar and
the intent to the same spelling.

Addresses are the opposite case and the union there is real: a Tron address
genuinely is base58check, and no normalization makes it hex.

The general lesson, which is why this section exists rather than a silent fix:
**a chain's wire format is not its storage format.** Ask what the ingestion layer
writes, not what the RPC returns.

### 1b. Migration 36 shipped a terminal that could not commit — migration 38

Found by a multi-agent adversarial map of the exit's write sequence against every
trigger it touches, not by a test: nothing exercises the exit yet, because nothing
writes the Tron sidecar row it depends on.

`assert_evm_sweep_execution_parent_consistency`'s `expired_unsent` arm requires
`item.status = 'skipped'`. At exit time the item is `reserved` —
`validate_new_evm_sweep_leg_execution` requires that when the execution row is
created, and the reserved-iff-active-hold rule keeps it there. But
`protect_evm_sweep_item_pre_sign_lifecycle` (migration 25) permitted only

    queued   -> reserved | skipped | cancelled
    reserved -> cancelled

and **it was never replaced**. Migration 36 rewrote six lifecycle functions and
that was not one of them. So `UPDATE evm_sweep_items SET status='skipped'` raised
23514, and leaving the item `reserved` tripped migration 36's own parent barrier
and the reservation barrier. **Neither ordering committed.** The terminal added to
release a wedged fee hold could not itself be written — the exact class of defect
this design exists to prevent: a rule that reads correct and is unsatisfiable.

Migration 38 makes it reachable, and the shape of the fix matters. A bare
`reserved -> skipped` would be an escape hatch: `assert_evm_sweep_reservation_consistency`
pairs a skipped item with a *released* hold, so any writer could hand money back
to a project with one UPDATE and no no-send proof behind it. The new arm therefore
requires both

* a leg execution for this item already in `expired_unsent` — which forces the
  proof-carrying write to happen FIRST; and
* `skip_reason_code = 'expired_unsent'`, so the row states why it left.

The forced ordering is safe because the parent and reservation barriers are
`DEFERRABLE INITIALLY DEFERRED` and see only the coherent final state.

Migration 38 also fixes a second defect in migration 36: the no-send proof read
the leg's allocation with no `ORDER BY`, while
`uq_evm_sweep_nonce_allocations_execution_generation` permits one per generation.
A reclaimed leg carries several, so the proof could test *nonce-is-NULL* and
*intent-exists* against a terminalised earlier row while the live allocation said
otherwise — and those two facts are what make the exit safe.
`assert_evm_sweep_broadcast_state_consistency` already ordered its equivalent
lookup; the leg guard did not.

Two further requirements the exit's writer must satisfy, recorded here because
migration 36's design note omitted them and a test now pins each:

* `ck_evm_sweep_leg_executions_lease` requires `lease_owner`,
  `lease_acquired_at` and `lease_expires_at` **all NULL** for any status other
  than `signing`, so the terminalising UPDATE must null all three — while not
  touching `lease_fencing_token`, `attempt_count` or `last_attempt_at`, which the
  lifecycle guard's status-change branch forbids changing.
* `ck_evm_sweep_items_skip` requires a non-blank `skip_reason_code` on the same
  UPDATE.

### 2. `expired_unsent`, and why it is sound

A Tron sweep can sign, broadcast, and never be included. Before migration 36
there was no `signing → queued` transition and no terminal a committed execution
could reach, so the leg sat in `signing` forever and its fee reservation stayed
`active` forever. That hold feeds `active_project_asset_holds`, which feeds
**both** the customer's available-balance projection and the outbound solvency
gate — so one unincluded Tron sweep would permanently understate a project's
balance and permanently shrink what it may withdraw.

`expired_unsent` releases the hold and lets the address be re-planned. It is safe
for exactly one reason: **on a protocol whose signed bytes carry an expiration,
that expiration passing without inclusion is a definitive proof the bytes can
never be included.** Bitcoin has the same property through its chosen input set.
EVM has no such property — a signed EVM transaction stays minable until its nonce
is used — so the trigger refuses any nonce-bearing execution, and
`TestAnEVMLegCanNeverExpireUnsent` proves it against a real prepared EVM leg.

The proof has four independent clauses, none of which fires on the EVM path and
each of which is therefore individually deletable without breaking any other
test:

1. the allocation's nonce is NULL (excludes every EVM leg);
2. the sidecar's typed `expiration` has passed;
3. no broadcast attempt is `started` (nothing in flight this transaction does not
   own the outcome of);
4. no `chain_transactions` row carries the hash with `state <> 'reverted'`
   (expiration proves nothing can be included *from now on*; it says nothing
   about a block that already included it).

`tron_sweep_transaction_intents` exists so clause 2 is a typed `TIMESTAMPTZ`
comparison. The expiration is also in the intent's `protocol_identity` JSONB, but
a predicate over `->> 'expiration_ms'` compares text.

**A new allocation status rather than reusing `replaced`.** `replaced` requires
`broadcast_at IS NOT NULL` — it means a replacement transaction superseded one
that was actually sent — and a Tron intent can expire from `signed`, never having
been sent. Reusing it would have meant weakening a live EVM invariant to fit a
Tron case.

### 3. "A nonce was burned" and "bytes are on the wire" came apart

`protect_evm_sweep_leg_execution` blocked reclaim, `failed`, and `cancelled` on
`has_nonce_allocation`, computed as *an allocation row exists*. That was the same
question as *a replay slot was burned* only while every allocation carried a
nonce. Migration 35 broke that: a Tron allocation exists to hold the address lane
and commits to nothing.

The guards now ask the question each of them actually cares about — the nonce for
replay, the signed intent for in-flight bytes. For EVM both are unchanged, since
a `0x` allocation always has a nonce.

### 4. The read path validates instead of filtering

`runtime.namespace = 'eip155'` and `lower(signer.main_address) ~ '^0x…'` were
WHERE clauses, but neither chooses which row to read — the bound `blockchain_id`
does. They only asserted the row found had the expected shape, and as WHERE
clauses a mismatch returned zero rows, which every caller reported as the same
generic `ErrPolicyDrift`. They are now selected and checked in Go
(`NetworkIdentity`, `ProtocolProfile`), so a family mismatch says so.

Two consequences worth naming:

- `runtime.reference::bigint` is gone. That cast raises `22P02` on a Tron
  reference, aborting the transaction with a malformed-input error naming neither
  the chain nor the query. The EIP-155 fence is derived in Go and is zero off
  EIP-155, matching what the schema stores.
- `strings.EqualFold` is gone from custody checks. On base58check two addresses
  differing only in case are two different addresses, so folding them together
  would let a custody gate pass on a mismatch.

The queries that scan across networks cannot resolve one profile up front, so
they join the family facts as data (`familyJoinSQL`) and fold conditionally with
the same `CASE WHEN … THEN lower()` the schema itself uses in
`active_evm_address_lanes`. That mattered more than it looks:
`finalizeOneAuthoritativeDriftSession` has its family predicates inside a
`NOT EXISTS` testing whether a session's authority still holds, so a Tron session
would have looked like it had **lost** its authority and been failed for policy
drift. Failing sessions on the wrong chain is worse than ignoring them.

### 5. The policy digest moved to schema version 3

`AssetPolicy` gains `Namespace` and `Reference`; `ChainID` keeps its single
meaning of *the EIP-155 replay fence*, and must be zero elsewhere — the same
"not applicable is zero, never absent" rule the schema uses for fee columns.
The digest now covers the namespace, so a session queued under an EVM policy
cannot be planned under a Tron one even when both name the same asset key.

## 6. The Tron node layer, and three decisions that look wrong

`internal/evmsweep/tron_node.go` and `tron_fee_model.go` are a separate node
adapter rather than an implementation of `NativeBalanceRPC`, because three things
a Tron node can and cannot do differ from EVM in ways that change the design, not
just the types.

### Tron nodes serve no historical state

There is no `balanceAt(hash)`. The EVM observation's whole premise — that
`confirmed_effects_balance_atomic` and `node_balance_atomic` are comparable
because both are read at the same block hash — does not hold.

What replaces it:

- the confirmed-effects balance stays **authoritative** and is what the plan is
  built from. It is hash-bound, by us rather than by the node.
- the node balance becomes a **one-sided** cross-check at head. Because the
  address lane mutex means nothing else spends from a deposit address, the head
  balance can only be ≥ the confirmed balance — later deposits may have arrived,
  nothing can have left. Below is never benign: the node is behind, on a fork, or
  funds left by a path we do not control.

The alternative — passing the reference hash to a node that ignores it — would
write an observation row *claiming* a hash binding it does not have, and that row
is immutable evidence a plan is then built on.

`tronHeadBalanceIsConsistent` is a named function precisely so that "tidying" the
inequality into an equality is a deliberate act with a failing test attached. An
equality would fail on every deposit that arrived after the confirmed block, i.e.
constantly, and the natural next fix would be to delete the check.

### The fee ceiling ignores available bandwidth and energy

Tron charges a transaction against the sender's free and staked resources first
and burns TRX only for the shortfall, so reading those balances and shrinking the
ceiling looks obviously correct — and the shipped withdrawal path
(`pkg/blockchains/tron/utils/withdraw.go`) does exactly that, correctly, because
it prices and sends in one breath.

A sweep cannot. The ceiling is pinned into an immutable plan row and the
transaction is signed later, and free bandwidth regenerates and is consumed by
anything else the address does in between. **A ceiling the real fee can exceed is
not a ceiling.** So `tronMaximumFeeSun` takes no resource argument: it assumes no
free resource and charges full bandwidth plus full energy at current prices.

Over-reserving is safe and self-correcting — `evm_sweep_fee_settlements` records
what was actually charged and the hold is consumed against those records, not
against the ceiling. `AccountResourceAtHead` stays on the interface for
observability and the skip decision, not for this.

Note also the asymmetry Tron actually has, which the withdrawal path encodes and
is easy to get backwards: **bandwidth is all-or-nothing** per transaction (short
by one byte and the whole transaction's bandwidth burns as TRX), while **energy is
charged only on the shortfall**.

### Fee prices are read fresh, never cached

`getTransactionFee` and `getEnergyFee` are governance-settable and `getEnergyFee`
in particular has moved by more than an order of magnitude. The existing
`utils.ChainParams` helper caches the whole parameter set after one
`InitChainParams` and never refreshes it — fine for a withdrawal, wrong here: the
sweep planning policy has an explicit quote-freshness window, and a cache beneath
it would make a plan look freshly quoted while carrying a price from process
start. `FeePricesAtHead` reads both on every call and refuses to quote if either
is missing or non-positive, because a zero price yields a zero ceiling and a plan
asserting the sweep costs nothing.

### The nullable replay fence

Migration 34 made `eip155_chain_id` nullable and kept its `> 0` CHECK, so NULL is
legal and **zero is not** — and the pairing trigger requires the value present
exactly when the namespace is `eip155`. The Go models therefore had to become
`*int64`; they were `int64 not null` and could only write the one value the
database refuses.

That change had a trap the compiler cannot catch: `left == right` on two `*int64`
is legal Go that compares **addresses**. The read-back equality checks guarding
every plan insert kept comparing the field directly, so two distinct pointers to
the same chain id compared unequal and every insert reported "conflicts with
persisted evidence". It failed loudly only by luck — those call sites happen to
re-read what they wrote. `sameOptionalFence`, `sameReplayFence` and
`storedReplayFence` now hold the three comparisons the rule needs, each with the
NULL-vs-zero asymmetry stated.

## 7. Composition: `TRON_SWEEP_ENABLED`

The four items this ADR previously listed as missing — node adapter, sidecar
writer, worker, gate — now exist. Native TRX sweeping composes behind
`TRON_SWEEP_ENABLED`, default off. Two things about that composition are
decisions rather than mechanics.

### 7a. The lease had to learn its own family

`validPreparationLease` and `lockPreparationItem` both required
`canonicalLowerSweepAddress` — a lowercase `0x` string. Every base58check address
failed both, so `ClaimPreparation` returned `ErrNoPreparation` for every Tron
item and `validPreparationLease` would have rejected any lease that got past it.

The failure mode is why this is worth recording: **a lane that never claims work
is indistinguishable from a lane with no work to do.** Nothing errors, nothing
logs, the tasks tick normally, and no deposit is ever swept.

The fix is that `PreparationLease` now carries a `Namespace`, read from
`chain_runtime_identities` when the item is locked, and the address is checked
against that family's profile. The alternative — accepting either shape — was
rejected for the same reason the hash unions in migrations 34/36/37 were: an
address string cannot say which chain it belongs to, so a union would let a Tron
lease carry an address that spends somewhere else entirely. An unknown namespace
fails closed rather than falling back to EVM.

### 7b. A Tron broadcast refusal is not a rejection

`BroadcastInitial`'s callback maps an error to `ambiguous` and success to
`accepted`; there is no path that says "definitely rejected". On Tron that
conservatism is not merely safe, it is required: the refusal codes include
`DUP_TRANSACTION_ERROR`, which means the transaction was **already accepted**.
Treating a refusal as proof of a non-send would release the fee hold and re-plan
the address while the first transfer was still confirming.

So the broadcaster returns an error carrying the node's code, and the ambiguity
is resolved where it can be resolved honestly — by the expiration, via
`TerminaliseExpiredUnsent`. That is also why the Tron lane has no reconciliation
worker at all: the EVM lane asks the node about a hash and compares pending
nonces, and Tron needs none of it.

### 7c. The fee policy digest is derived, not configured

A plan pins the digest of the policy it was quoted under. On EVM that covers a
configured `NetworkPolicy`; Tron has no such configuration, since its prices come
from chain governance and are read fresh per quote. What remains to pin is the
*derivation* — the byte estimates and the deliberate decision to ignore free
resources — so `TronFeePolicyDigest()` hashes those constants. A configured
string would stay fixed while `tronNativeTransferBytes` changed underneath it,
and plans quoted under materially different rules would claim to share a policy.

## 8. TRC-20 sweeping

Both legs are now built, priced, reserved and signed. Four things about it are
decisions rather than mechanics.

### 8a. A gas top-up, not resource delegation

Tron gives every account free daily bandwidth, so it looks as though a deposit
address can always afford a transfer. It cannot: a contract call costs **energy**,
the free allowance covers bandwidth only, and an address that has never held TRX
has neither. Tron does offer `DelegateResourceContract`, which lends staked
energy without transferring TRX — genuinely cheaper, and deliberately not used.
It needs a different contract type, a staking position to delegate from, and its
own reclaim lifecycle. Funding the shortfall in TRX reuses the two-leg machinery
migration 33 already built and already enforces the ordering for.

### 8b. Four more silent gates

`lockERC20PlanItem` and `lockERC20ObservationItem` each carried four EVM
literals: a positive EIP-155 chain id, two lowercase-`0x` addresses, and an
`"evm:erc20:"` asset-key prefix. Every one refuses a Tron item, and all of them
returned `ErrNoERC20PlanItem` / `ErrNoERC20ObservationItem` — which is what an
*idle* lane returns. The asset-key prefix is now a `ProtocolProfile` field, and
`validReplayFenceForProfile` replaces `chainID <= 0` because off EIP-155 the
correct fence is exactly `0`.

### 8c. One TRC-20 encoder, not two

The sweep lane briefly had its own copy of the `transfer(address,uint256)`
encoder alongside `tronoutbound`'s. Two implementations of one wire format on a
money path is precisely how a plan ends up pinning a `calldata_digest` for bytes
that were never signed. There is now one, exported from the package that signs,
and it carries the positivity and 256-bit guards inline — `big.Int.FillBytes`
panics on an oversized value and silently encodes the *absolute* value of a
negative one, and an exported leaf should not depend on its caller having checked.

### 8d. The pairing had to mean what it read as (migration 39)

`validate_new_evm_sweep_leg_execution` binds each leg's execution to its planned
addresses — token transfer source→treasury, gas top-up treasury→source. That
pairing is the only thing between a treasury key signing a token leg and a
deposit key signing a top-up.

Migration 33 wrote it with `lower()` on **both** sides. Symmetric, so it matched;
that is why it survived review. But it made the comparison case-**insensitive**
over an address space where case is **significant**. Migration 39 restates the
whole function family-aware. EVM behaviour is byte-for-byte identical, because
`folds_case` is true there.

## 9. What the adversarial audit found

The lane was audited by an 18-agent fan-out before any funded soak, on the
grounds that ~4,000 lines of money-path code had been written and reviewed by
reading only. It reported 24 findings; 12 were adversarially verified and 10
survived refutation; the remaining 12 were reviewed by hand afterwards. **Fifteen
were real**, and every one was in code that had already been read and reviewed.

They fell into three groups, and the grouping is the useful part.

**Predicates that silently matched nothing** (the class this ADR already names).
Two `lower(effect.address)` folds against unfolded base58check parameters zeroed
the CONFIRMED-effects balance — the *authoritative* figure a plan is built from —
so every funded Tron wallet was durably `skipped` with nothing logged. Eight
family-blind gates in the TRC-20 claim path. A session opener filtered to
`asset.standard = 'native'`, which made the whole TRC-20 lane unreachable since
`QueueSession` is the only session opener.

**Rows that could never be written.** `PlanGeneration` was never set on either
Tron planner, so every plan INSERT would have been refused by
`plan_generation > 0`. `ck_evm_account_nonce_states_address` still pinned the
0x shape on the PARENT of the sweep's allocations — migration 35 widened the
child and left the parent — so the first durable write of every Tron signature
was refused (migration 40).

**Evidence that was not what it claimed.** A `PreparedSweepAttempt` built without
the nonce-state id, the allocation fence, or the wire bytes, which
`validInitialBroadcastAttempt` requires — so no Tron sweep could broadcast, on
either the fresh or the replay path. A comment asserting the constant call
checked the ABI return value when it only checked the VM outcome, so a TRC-20
token reporting failure by returning `false` would be funded and broadcast.

### 9a. Two limits accepted rather than papered over

**The gas top-up now prices account activation.** A deposit address needing a
native top-up has never held TRX — TRC-20 receipts write contract storage and do
not create a Tron account — so it is unactivated and the treasury pays to create
it. The shipped withdrawal path prices this; the sweep planner did not, and
under-reserved by roughly 3.4× in exactly the case the top-up exists for. The
requirement always assumes activation is owed rather than reading the account
store, because the ceiling is pinned before the transfer happens and
over-reserving self-corrects through fee settlements.

**The broadcast holds the sweep session row while it talks to the node.**
`BroadcastInitial` sends inside the transaction that took
`lockReservationSessionForItem` — deliberate, because recording the send
atomically with the attempt state is what stops bytes reaching the wire with no
durable record. The consequence is that one session covers every deposit wallet
of a project/asset pair, so a reservation for a *different* item waits out any
in-flight broadcast. The config now requires the broadcast budget to fit inside
the reservation budget, which makes the wait survivable but does not make the two
concurrent. The real fix is narrowing that lock to `FOR SHARE` — neither path
modifies the session, both take it only to serialise against cancellation — and
that is shared EVM money-path locking that wants review, not a drive-by change.

## What is NOT done

**A durable per-item attempt counter.** `nextReservableItem` draws at random from
the first 50 eligible items rather than taking the lowest id, because nothing
records a *failed* observation — an item that reliably fails would otherwise sort
first every tick and starve every other item. Random selection bounds the blast
radius; it does not quarantine the item. The real fix is a schema change, worth
doing if the soak shows items failing repeatedly.

**A two-leg TRC-20 expiry.** `TerminaliseExpiredUnsent` excludes ERC-20-plan
executions outright. A two-leg plan shares ONE hold, so if the token leg expires
after the gas top-up settled, part of that hold was really spent by the treasury
and releasing all of it credits the project for money that left. Failing closed
understates a balance; a wrong release overstates it, and only one of those is
recoverable. Splitting it needs its own schema.

**An end-to-end Tron sweep against a database.** Every query in the lane is now
executed against the live schema by `tron_sql_schema_test.go`, which catches the
misspelled-identifier class outright. What is still missing is a full-fixture
proof that a funded Tron deposit wallet is observed, planned, reserved, signed,
broadcast and settled — blocked on the same gap as the two-leg ERC-20 proof:
the sweep fixtures have no signable treasury.

## Consequences

- Adding a third family to the sweep lane is now a `ProtocolProfile` entry plus a
  node adapter and an encoder — not an edit to nine queries.
- `evmsweep` is a misnomer. It was kept deliberately; see the dropped rename
  above. The package doc should say so.
- TRC-10 is refused at policy validation. It is a native protocol transfer with
  its own message type, so it needs its own encoder, and admitting it earlier
  would let a plan reach the signer unserializable — with a hold already active.
