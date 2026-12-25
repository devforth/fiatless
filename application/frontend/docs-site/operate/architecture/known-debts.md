---
title: "Known debts and roadmap"
---

# Known debts and roadmap

What this release does not do, and what we would build differently today. None of it loses money or sends a payout
twice: [the database](money-rules.md) prevents that.

## Not in this release {#not-in-this-release}

- **An external signer** (MPC, an HSM or a signing service). The api holds the seeds
  ([Custody](../security/custody.md)).
- **A second approver for a payout** ([Payout approval](../run/money-lanes.md#payout-approval)).
- **Several nodes for one network,** with failover and one node checked against another. Fiatless believes the node you
  connect ([Nodes](../connect/nodes.md#trust-model)).
- **EVM networks whose node does not trace** ([What the node must answer](../connect/evm-nodes.md#node-requirements)).
- **Cheaper sweeps:** permits instead of gas top-ups, and rented energy on Tron.
- **Your own price sources,** set in the console.
- **Bitcoin payments before their first confirmation.**
- **One transport rule for nodes.** A test network still accepts plain HTTP to a public node, and mainnet does not
  ([Transport](../connect/nodes.md#transport)).
- **A generated map of the database** in these docs.
- **What other gateways offer:** Lightning, invoices and a payment page, e-commerce plugins, batch payouts, more coins,
  tokens on XRPL, and client libraries.

## Debts in the code {#debts}

**The backend**

- **Old names.** The schema calls a network a blockchain, and payouts live in `withdrawals`. The
  [glossary](index.md#glossary) maps them.
- **Ethereum and BSC have settings of their own,** while every other EVM network uses `EVM_<chain id>_` settings.
- **Checks for nil on every call,** where a constructor should check once.
- **Protocol facts written twice,** in Go and in SQL, such as the shape of a hash.
- **Tests that wait on the real clock,** or build their rows with triggers switched off, so that a fixture can hold a
  state production never reaches.

**The console**

- **A second reader.** It reads the database with its own SQL instead of asking the api.
- **It starts as it is imported,** instead of from a separate configuration and start.
- **Permission keys are plain strings.**
- **Colours are written in many components** beside the palette's.
- **A database notification for every changed row,** and no metric watches their queue.

A daily job checks the dependencies that ship, and fails on a high or critical advisory.
