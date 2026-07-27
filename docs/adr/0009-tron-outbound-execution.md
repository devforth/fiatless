# ADR 0009 — Tron outbound execution

Status: accepted. Default OFF (`TRON_OUTBOUND_ENABLED=false`), required on mainnet
whenever the canonical Tron runtime is enabled.

## Context

ADR 0006 built EVM's outbound lane around a nonce. A nonce is what makes an EVM
send resolvable: if account nonce has moved past the transaction's, something at
that slot was mined, and reconciliation has to work out whether it was ours.

Tron has no nonce. Replay protection is a reference block plus an expiration
baked into the signed body. That difference is not a gap to paper over — it is
strictly better evidence, and this lane is designed around it.

## Decision

### The expiration is the proof

A Tron transaction carries `expiration` inside the bytes the signature covers.
Once that timestamp passes, no node will ever include it. So a send whose outcome
was never learned becomes decidable by waiting, with no node poll and no
reconstruction:

- the expiration has passed, **and**
- no `chain_transactions` row carries the transaction's hash

Both are required. Expiry alone proves nothing — a transaction can be included
right up to its expiration, and the scanner may simply not have caught up. That
is why the recovery loop must not run ahead of the canonical scanner: it reads
the scanner's output as the second half of its proof.

When both hold, the transfer definitively did not happen: the holds are released,
the withdrawal returns to `queued`, and it may be signed again.

### One live signed transaction per withdrawal

Migration 32's guard blocks a second signing while any of these is true:

- a Tron intent for that withdrawal has `expiration > clock_timestamp()`
- an `outbound_broadcast_attempts` row for it is `started`
- a `chain_transactions` row carries its hash and is not `reverted`

`ExpirationWindow < LeaseDuration` is refused at worker construction for the same
reason. A signed transaction that outlives its own lease could be re-signed by
another replica while still includable, which is exactly the double send the
guard exists to prevent.

### Recovery does not take the lease

Migration 8 fences a withdrawal's lease as immutable while it is in `signing` —
owner, acquisition time and fence cannot change, and expiry cannot decrease. That
rule makes a signed transaction belong to exactly one signing episode.

So `RecoverNext` does not claim the withdrawal. It proves the transaction is dead
and moves the withdrawal out of `signing` in a single transaction, under whatever
lease is already there. Exclusivity comes from the row lock and the one-shot
status transition, not from ownership: two recovery replicas racing the same
withdrawal serialize, and the loser finds nothing left in `signing`.

### An unknown send is never called a failure

`Broadcast` distinguishes three outcomes. A definite node rejection is a
rejection. A transport error is **ambiguous**, not failed — the request may well
have reached a node. Recording it as rejected would be a claim the code cannot
support, and acting on it would risk a second transfer. Ambiguity is left
unresolved on purpose; the expiration decides it later, with proof.

### No settlement loop

An accepted send hands the withdrawal to the canonical scanner, which confirms it
through the same `chain_transactions` path as a deposit. There is nothing chain-
specific left to settle. The only case needing its own loop is the one the chain
cannot resolve on its own: a transaction whose expiration passed without ever
being included.

## Consequences

- Two recurring tasks, not four: `canonical-tron-withdrawal-broadcast` and
  `canonical-tron-withdrawal-recovery`. EVM's settlement and reconciliation loops
  have no Tron equivalent.
- A stuck withdrawal is unavailable for at most one expiration window plus the
  scanner's confirmation lag, and never longer.
- `TRON_OUTBOUND_MAX_FEE_SUN` is a hold, not an estimate. Tron charges bandwidth
  and energy in TRX, so the ceiling must cover the worst case or a send will be
  admitted the project cannot pay for.
- The treasury signer signs the transaction id directly (`sha256` of the body).
  The wallet's `SignTransaction` helper hashes what it is given, so it is
  deliberately not used here — it would sign a digest no node checks.
