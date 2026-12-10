---
title: "Known debts and roadmap"
---

# Known debts and roadmap

What this release does not do, and the parts of its code that would be built differently today. Each debt says what
it costs now; none of them loses money or lets a payout go twice, since the rules that prevent that live in the
database ([Why the money rules live in PostgreSQL](money-rules.md)).

## Not in this release {#not-in-this-release}

Considered for later releases, in no fixed order:

- **An external signer**: MPC, an HSM or a signing service. The api holds the seeds, so its host belongs to the people
  who may move the funds ([Custody](../security/custody.md)).
- **A second approver for a payout.** One person approves a held payout
  ([Payout approval](../run/money-lanes.md#payout-approval)).
- **Several nodes per network**: failover, reads routed by kind, and one node's answers checked against another's.
  Until then Fiatless believes the node you connect ([Nodes](../connect/nodes.md#trust-model)), and with it goes a check
  that an EVM block's transactions and receipts match its header.
- **Cheaper sweeps**: a permit (EIP-2612) where a token supports one, so no gas top-up is needed; energy rented on Tron
  instead of TRX burned; one approval for the rest; and the cheapest safe path chosen per token from measured costs.
- **Price sources an operator defines in the console**, each tested live before it is saved and mapped per coin, under
  the same freshness and quorum rules as the built-in ones.
- **Bitcoin payments shown from the mempool**, before their first confirmation.
- **EVM networks whose node does not trace.** Every EVM network needs a node that answers `debug_traceBlockByNumber` or
  `trace_block` today ([EVM nodes](../connect/evm-nodes.md)).
- **One node transport rule for both modes.** On mainnet a node is reached over TLS or at a private address, while a
  test network accepts plain HTTP to a public host ([Transport](../connect/nodes.md#transport)): the one rule in this
  release that differs between the modes.
- **A database map in these docs**, built from each definition's header, and **one migration per release**, folded at
  tag time, with a new baseline for each major release.
- **What other gateways offer**: Lightning, invoices and a hosted payment page, e-commerce plugins, watch-only extended
  public keys (no hot keys on the server), batch payouts, more coins (Litecoin, Dogecoin, Monero, TON, Bitcoin Cash),
  token payments on Solana and XRPL, notifications without Prometheus, and client libraries.

## Debts in the code {#debts}

**The backend.**

- **Two cores decide unrequested money.** Accepting or dismissing money that arrived at a customer address unasked has
  one implementation per incident and one per payment, each with its own lock order; a fix to the lock order has been
  needed in both. One set-based core, called with one incident or with a payment's, would hold one order. It changes a
  money door's locking, so it waits for a release with room for its race tests.
- **Old names for networks and payouts.** The schema calls a network a blockchain (`blockchains`, `blockchain_id`),
  `chain_id` means a network's chain on `blockchains` and the EIP-155 number elsewhere, and payouts live in
  `withdrawals`. The [glossary](index.md#glossary) maps them; the renames touch most of the code.
- **Ethereum and BSC are built in.** Their settings and a few branches are fixed in the code, while every other EVM
  network comes from data added in the console. Describing all of them with the same network data means renaming
  settings, so it waits for a settings clean-up.
- **Defensive nil checks.** Many methods check their receiver, context and dependencies on every call instead of once
  in their constructor. New code validates in constructors
  ([CONTRIBUTING.md](https://github.com/devforth/fiatless/blob/main/CONTRIBUTING.md#go)).
- **Tests and the clock.** Some tests wait on the real clock, some assert an error's wording rather than its code or
  constraint name, and test names follow two styles. Lanes would gain an injectable clock, and each family one shared
  fake node.
- **Fixtures that switch triggers off.** Many tests build their rows with the table's triggers disabled instead of
  through the code that writes them in production, so such a fixture can hold a state production never reaches.
- **Integer conversions the linter does not check.** About a hundred places convert a block position, a nonce, decimals
  or a depth between a node's unsigned and the schema's signed integers. gosec's overflow rule (G115) is left out of
  the lint until each is reviewed and checks its range where it converts.
- **Protocol facts written twice.** Hash and address shapes are checked per column, and some protocol constants exist
  both in Go and in SQL, with no shared SQL function or domain between them.
- **Refusals the suite never reaches.** The test suite provokes part of the schema's refusal branches, not all;
  `application/backend/scripts/ci/refusal-arms.sh` measures how many, and a test keeps the number from falling.
- **Rules enforced by matching text.** The release contract, `scripts/release/verify-production-contract.sh`, is a long
  shell script that greps the repository, and several tests read other files' source. A change to a comment, a page or a
  CI step can fail a test far from it; [CONTRIBUTING.md](https://github.com/devforth/fiatless/blob/main/CONTRIBUTING.md#guards)
  lists each guard.

**The console.**

- **A second backend.** The console reads the database itself, with SQL in TypeScript strings across many modules,
  rather than through one typed access layer or the api.
- **Start-up by side effect.** Its main module builds the configuration and starts the server as it is imported, in an
  order that matters, instead of a pure configuration builder and a separate start.
- **Loose types at the edges.** Permission keys are plain strings, and the framework's objects are cast where the
  console meets them.
- **Copied test harnesses.** Each API test file carries its own fake Express app and skips the session check; one
  shared harness and one test through the framework's real authorization would replace them.
- **Three ways to style.** Component styles hold hundreds of literal colours beside the palette's tokens.
- **Change signals per row.** The console hears about new rows through a trigger per inserted row on busy ledger and
  scanner tables, and the notification queue they fill is not watched by any metric.

**Dependencies.** The console's development tools carry moderate advisories, through `@vue/test-utils`, its HTML
formatter and that formatter's file matching; none of them reaches the image. The console's browser bundles carry low
and moderate ones in libraries the console framework and its assistant install (unhead, KaTeX, the AI SDK's provider
utilities); unhead and KaTeX fix theirs only in major releases those packages do not take yet. The daily security
workflow fails on any high or critical advisory in what ships.
