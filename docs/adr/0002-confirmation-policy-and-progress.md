# ADR 0002: Versioned confirmation policies and Back Office progress

- Status: accepted for v1 implementation; network values require operator approval before mainnet
- Date: 2026-07-11

## Context

Fiatless must show exchange-style progress without treating an RPC node's latest
height as processed truth or inventing block counts for protocols that expose
real finality phases. A normal policy edit must not silently change the release
threshold of a transaction already detected.

## Decision

Confirmation policy is versioned per concrete blockchain. A transaction
snapshots the effective policy ID, version, mode, and required count or target
phase when it is first canonically included. Policy edits apply to future
transactions unless an explicit, audited override workflow is used.

Count-based progress is calculated only from the continuously processed
canonical scanner position:

```text
current = max(0, processed_position - inclusion_position + 1)
remaining = max(required - current, 0)
required_position = inclusion_position + required - 1
progress_percent = min(100, floor(current * 100 / required))
```

The inclusion position counts as confirmation one. Arithmetic must reject
overflow. A stale scanner freezes the last calculated value and the API marks
it stale; clients never estimate progress from wall-clock time or a raw node
head.

Supported policy modes are:

- `count` for Bitcoin, Tron/BSC/dynamic EVM when explicitly configured;
- `safe_tag` or `finalized_tag` for EVM networks whose configured node proves
  those tags reliably;
- `commitment` for Solana, normally targeting `finalized`;
- `validated` for XRPL.

Phase modes return `current_phase` and `target_phase`; numeric count fields are
JSON `null`. Reorged transactions become `reverted`, lose their canonical
inclusion, and start from a new inclusion if observed again.

## Tron display fixture

The v1 acceptance fixture uses a count policy requiring 19. If a transaction is
included at `H` and the contiguous scanner checkpoint reaches `H + 4`, the API
returns current `5`, required `19`, remaining `14`, progress `26`, and state
`confirming`. It becomes confirmed at `H + 18`.

This value is an acceptance fixture and testnet/example policy, not a universal
Tron mainnet recommendation.

## Mainnet gate

Fiatless must not silently seed or inherit mainnet count values. Before enabling
each concrete mainnet network, operators must approve an ADR amendment recording:

- policy mode and count/target;
- node/provider finality guarantees and fallback behavior;
- scanner stale threshold and retained reorg window;
- asset/risk overrides, if any;
- activation position/time, actor, reason, and rollback procedure.

Dynamic EVM networks always require an explicit policy and never inherit the
Ethereum or BSC policy merely because they share an execution model.

## Consequences

The API is the only confirmation arithmetic authority. AdminForth renders the
returned read model and never queries a node per row. Persisted policies are
immutable; a small mutable head selects the active version. This adds a
confirmation reconciler and policy administration work, but preserves auditability
and makes `5 / 19` reproducible from stored facts.
