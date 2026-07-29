# ADR 0012 — The Token-2022 profile Fiatless v1 accepts, version 1

Status: accepted (the profile), open (its implementation)

Profile version: **1**. Any change to the accepted set below is a new version
of this ADR, not an edit to this one.

## Context

Token-2022 is not "SPL with a different program id". It is SPL plus a set of
extensions, several of which change what a transfer *means*:

- a **transfer fee** takes a cut, so the amount that arrives is not the amount
  sent;
- a **transfer hook** runs third-party code on every movement;
- **confidential transfers** hide the amount from us entirely;
- a **permanent delegate** can move a holder's balance without the holder;
- **default-frozen** mints hand out accounts that cannot transact until the
  issuer says so;
- **interest-bearing** mints make the displayed balance a function of time.

A payment system credits a merchant for what arrived and pays out what it
believes it holds. Every extension above breaks one of those two sentences.
Supporting "Token-2022" as a single checkbox would therefore be a promise the
ledger cannot keep, and the failure would be silent: a deposit credited at the
sent amount while the fee took a slice, or a sweep that moves nothing because a
hook refused.

The repository already fails closed here — `internal/chainsync/solana` refuses
a Token-2022 mint rather than decoding it, and the sweep engine asserts that
Token-2022 is not sweepable — but "refused" is not the committed v1 scope, and
the goal document requires this ADR to land **before** the first implementation
commit.

## Decision

v1 accepts a deliberately narrow Token-2022 profile: **the subset that behaves
exactly like original SPL**. Anything that could make the arriving amount, the
holder, or the spendability differ from SPL is refused.

### Accepted

**Program.** Exactly
`TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb`. One program id, no aliases.

**Mint.**

- initialized, and fungible;
- registered decimals equal the on-chain mint's decimals;
- **no mint extensions at all**;
- `freeze_authority = None`;
- `mint_authority` is either `None`, or the exact key recorded and explicitly
  approved at asset admission. A later change to that authority **quarantines
  the asset** — it does not silently continue.

**Token accounts.**

- initialized, unfrozen, and non-native;
- the exact expected program, mint and owner;
- no delegate and no close authority;
- no account extension except `ImmutableOwner`, and that only on an associated
  token account.

**Amounts.** Exact unsigned atomic values across the full Solana `u64` range.
No float, no scaling through a wider or narrower type.

### Refused, quarantined, and visible

Every other mint or account extension, unknown TLV data, transfer fees,
withheld amounts, transfer hooks, confidential-transfer state, default-frozen
state, interest-bearing mints, non-transferability, permanent delegates, and
any authority or profile drift from what was approved.

A refusal is not a silent skip. The asset is **persisted as quarantined with a
safe reason naming the extension or the drift**, and that reason is visible to
an operator. The distinction matters because the two failure modes look
identical from outside: an asset nobody deposits to, and an asset whose
deposits are being dropped.

### Not sweepable, separately from not depositable

Even an accepted-profile Token-2022 asset is **not consolidated** by the sweep
lane in profile version 1. Consolidation is the path where "the amount that
arrives is not the amount sent" would be discovered last and cost most, and the
lane already asserts this refusal rather than leaving it to be found.

## Consequences

**What this buys.** The accepted profile is, by construction,
indistinguishable from original SPL at every point where money is counted. The
existing SPL decoder, withdrawal path and accounting therefore hold without a
second set of rules to keep in step — which is the failure this project has hit
repeatedly, most recently where a fee-purpose spelling in one guard did not
match a settlement role in another.

**What it costs.** Most real Token-2022 mints in circulation carry at least one
extension, so this profile accepts a minority of them. That is the intended
trade: a merchant told "we do not list this token" has a problem they can act
on; a merchant credited the wrong amount does not know they have one.

**What it forbids.** Widening this set by argument. A profile change requires a
new ADR version **plus positive and negative boundary fixtures** — every
accepted field and authority proved accepted, every refused extension and every
authority-drift boundary proved refused. Without those, a widening is an
assertion.

## Implementation notes for whoever builds it

- The refusal must be **per asset**, never per chain. One bad mint taking the
  Solana decoder down was a real defect in this repository, closed earlier;
  do not reintroduce it by refusing at the runtime level.
- Mint state must be re-checked, not cached from admission: `mint_authority`
  drift is an accepted-to-quarantined transition that can happen at any time.
- The quarantine reason is operator-facing text and must name the specific
  extension or authority, not "unsupported".
- `internal/solanaoutbound`'s destination preflight already refuses a
  Token-2022 account by program id when validating an SPL destination; that
  check is about the ORIGINAL token program and must not be loosened to admit
  Token-2022 destinations as a side effect of this work.

## References

- Goal document, section 2, "Chains and assets" — the authoritative wording
  this ADR restates and commits to.
- [[Fiatless v1 Current-State Re-Audit — 2026-07-28]], section 5: "Token-2022
  is quarantined/fail-closed, not actually supported, and quarantine is not
  persisted or operator-visible."
- ADR 0010, the chain-neutral sweep lane, for why sweepability is decided per
  asset standard rather than per chain.
