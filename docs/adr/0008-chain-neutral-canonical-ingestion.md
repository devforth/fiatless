# ADR 0008 — Chain-neutral canonical ingestion, and Tron as its second instance

Status: accepted — 2026-07-26

> **The migration numbers in this ADR are pre-v1 and no longer resolve.** G0
> replaced the audited stream with a compact baseline, so nothing in
> `application/backend/migrations` carries these numbers any more. They are kept
> rather than renumbered because this record describes what was decided against
> the schema of its day, and rewriting the numbers would falsify that. Read them
> as history; for the current schema, read the baseline itself. The in-tree pin
> guard enforces only in-range references, so it does not and cannot flag these.

## Context

Canonical ingestion was written for EVM and lived in `chainsync/evm/live`: the
durable checkpoint lease, the cursor, reorg detection and rewind, the pre-rewind
spend fence, and the atomic block/checkpoint commit — about 900 lines, plus a
provisioning seeder of about 250.

Fiatless claims five chains. Adding four more the way EVM was built would mean
four more copies of that machinery. The machinery is not where a chain differs;
it is where a chain's money is protected. Four copies would be four independent
places for a reorg to be mishandled, four lease implementations to get wrong,
and four opportunities for one of them to drift silently from the others.

Reading the EVM code closely, almost none of it was actually EVM-specific. The
types the scanner passes around — a hash-bound head, a block header, a decoded
transaction, a canonical event, a signed ledger effect — were already documented
as source- and network-independent. Exactly one type was genuinely a chain's
own: the raw node observation that a chain's Source produces and its Decoder
consumes. An EVM receipt log and a Bitcoin transaction output have nothing in
common, and forcing them into a shared shape would push chain detail into the
shared machinery, which is the opposite of the goal.

## Decision

The canonical live lane moves to `internal/chainsync/scan`, parameterised over
the chain-owned observation type: `Scanner[O]`, `Source[O]`, `Decoder[O]`.
Everything else — lease, cursor, reorg rewind, spend fence, checkpoint advance,
`CanonicalTransaction`, the drain loop and multi-network provisioning — is
shared and written once.

**Adding a chain is now a Source, a Decoder, and a small `live` package that
pins the chain's durable stream name.** Nothing else. A chain that writes a
scanner is doing it wrong.

The provisioning seeder moves to `internal/chainsync/provisioning` on the same
principle: the rows it writes (CAIP-2 runtime identity, allowlist revision,
canonical native asset, asset lifecycle state, confirmation policy and head) and
their ordering constraints are identical for every chain. A chain supplies its
CAIP-2 namespace and reference, its native decimals, and its audit strings.

EVM keeps its existing spelling through type aliases in
`chainsync/evm/scan_aliases.go`, and `chainsync/evm/live` becomes a thin
instantiation. Every EVM test passes unchanged, which is the evidence that the
extraction preserved behaviour rather than merely compiling.

Each chain owns a distinct stream (`live:evm:canonical:v1`,
`live:tron:canonical:v1`). Two chains sharing one cursor would be a silent
corruption, so the stream is validated configuration rather than a constant, and
each chain's `live` package fixes its own value instead of accepting a caller's.

## Tron, the second instance

Tron supplies:

- an `Observation` carrying its contract type, addresses, SUN value, fee and
  event logs;
- a `Decoder` producing native TRX transfers, TRC-20 transfers against an
  allowlist, and a fee event;
- an `RPCSource` joining each block with its transaction-info list;
- a `runtime` bundle composing the scanner, confirmation worker and watchdog.

Three Tron-specific decisions are worth recording, because each is a place the
obvious choice is wrong.

**A failed transaction still posts its fee.** Tron charges for burnt energy even
when a contract reverts. That charge is real money leaving the account, so a
failed transaction emits a fee event and nothing else. Treating failure as
"nothing happened" would leave the ledger overstating the balance.

**A successful transaction is not the same as a successful contract call.** Tron
marks the transaction `SUCCESS` while the contract reverted. The source requires
agreement from the transaction result, the info record, and the receipt; taking
the transaction's word alone would credit value that never moved.

**Addresses are stored checksummed.** `TronAddress.Base58()` looks like the
canonical accessor and is not: it encodes the raw bytes with no base58check
checksum, producing a string that cannot be parsed back. Deposit wallets store
`String()`, which includes it. The decoder normalises every encoding — 21-byte
hex, bare 20-byte TVM log words, base58check — through `String()`. Using
`Base58()` would have made every Tron deposit fail to match its wallet: the
deposit would be ingested, attributed to no wallet, and silently invisible.

Tron reports no safe or finalized head tag, so its source populates only the
observed head and the scanner anchors bootstrap behind the accepted reorg
window. That is the conservative branch the scanner already had.

## Consequences

The extraction surfaced a latent money-safety hole that only a second chain
could reveal. Migration 15's withdrawal spend gate matched
`stream = 'live:evm:canonical:v1'` literally and scoped itself to EVM-shaped
networks. Correct while EVM was alone; with a second canonical runtime a Tron
withdrawal reservation would have been admitted with **no checkpoint health
check at all** — no staleness, lag, halt, error or revision gate. Migration 31
replaces it with a chain-neutral, fail-closed rule: a network is canonical once
it has an immutable runtime identity, and a canonical network must have exactly
one canonical live checkpoint and that checkpoint must be healthy.

Chains with no canonical runtime keep their previous behaviour deliberately.
Bitcoin, Solana and XRPL have no checkpoint to be healthy yet; refusing their
withdrawals would take working money paths offline to guard a risk they do not
carry. Each gains the gate the moment it gains a runtime identity.

Canonical Tron is disabled by default and, when enabled, replaces the legacy
block parser rather than joining it — the two write deposits on different models
and running both would double-count. A configured-but-unprovisionable runtime
aborts startup rather than falling back.

Tron withdrawals remain closed. They need their own outbound execution lane:
Tron has no nonce, so replay protection comes from a reference block and an
expiration window, and the durable single-send guarantees that
`evmoutbound` provides have no Tron equivalent yet.

## Admitting an asset, and adopting the revision it publishes

Canonical ingestion is pinned to an *asset allowlist revision*: a row in
`asset_allowlist_revisions` whose `manifest` is the complete, immutable list of
assets the network will recognise. Until now nothing in the tree could publish a
second one. The only writer was the provisioning seeder, which hardcodes
`revision = 1` with a native-only manifest — so no ERC-20, TRC-20, SPL token or
XRPL IOU could ever be ingested, and every sweep test had to hand-write a
superseding revision in SQL.

Three schema facts dictate the shape of the fix, and none is negotiable:

- **The manifest is a snapshot, not a delta.** Revision N+1 must repeat every
  asset in N, or those assets vanish from the runtime the instant N+1 activates.
- **Revisions are immutable and undeletable**, enforced by trigger. A wrong
  manifest can never be corrected — only superseded.
- **`chain_assets.registered_revision` is an immutable FK into the revision.**
  The revision row must therefore be written *first*, already containing an
  asset that does not exist yet. That is only possible because the asset's ID is
  derived deterministically from (blockchain, asset_key).

**The asset is one value, not three fields.** `AdmitAsset` takes an
`assets.CanonicalAsset`, which carries key, standard and identity together. The
first version took them separately, which was wrong: the runtime binding
re-derives the key from the identity and rejects the manifest if they disagree,
and the resulting revision is uncorrectable. Three independent fields meant
three ways to permanently brick a network. The validation test has no
"key disagrees with identity" case because the type makes it unrepresentable.

**The manifest must prove it loads before it commits.** The admission
transaction runs the real `runtimeassets.Load` against what it just wrote and
rolls back on rejection. Without it, a malformed manifest would be published
immutably and every subsequent startup would fail with no way back. That check
immediately caught a bug in its own implementation: `activated_at` was stamped
with `clock_timestamp()`, but every consumer resolves the live manifest with
`activated_at <= CURRENT_TIMESTAMP` — transaction-start time. A revision
stamped from the wall clock activates *after* the instant its own transaction
compares against, so it was invisible to itself.

### Publishing without adopting is a chain-wide outage

Two families of gate read the revision, and they are only simultaneously
satisfiable while `checkpoint.allowlist_revision` equals the newest activated
revision:

- one family requires an object's revision to equal the **checkpoint's**
  (the migration-15/31 spend gate, the outbound claim join, sweep planning);
- the other requires it to equal the **newest activated** revision
  (`evmoutbound/canonical_checkpoint_gate.go`, `evmsweep/store.go`, the
  external API).

Nothing ever wrote `chain_sync_checkpoints.allowlist_revision` after the single
INSERT at provisioning. So publishing revision N+1 stopped *every* asset on the
chain from being selected for withdrawal, broadcast or sweep — not just the new
one — and a restart could not repair it, because the runtime pins itself to the
newest revision and `provision.go` then refuses to start against a checkpoint
still reading N.

`AdoptAllowlistRevision` closes that window, and admission calls it **inside the
same transaction**, so a published-but-unadopted revision is unrepresentable.
Adoption advances the checkpoints *and* every existing `chain_asset_states` row:
an asset left behind at N stops being selectable the moment N+1 activates, so a
token that worked yesterday would silently stop today.

Adoption is fenced, not forced. It refuses while a scanner holds a live
checkpoint lease — that scanner is mid-cycle and would otherwise commit a block
tagged N under a row that now reads N+1 — and it refuses a halted checkpoint
rather than re-pointing one an operator is investigating. Both refusals roll the
whole admission back.

**The scanner now notices.** A running process keeps its revision in memory, so
after adoption its claim predicate misses. That previously surfaced as
`ErrLeaseUnavailable`, which `Drain` reports as benign contention — the cursor
would freeze silently, with no halt, no `last_error`, and nothing to distinguish
it from a healthy standby until the staleness watchdog eventually aged it out.
The claim now distinguishes the case and returns `ErrAllowlistRevisionDrift`,
which propagates as a real error. The process still needs a restart to re-pin
its decoder; what changed is that the need is now loud.
