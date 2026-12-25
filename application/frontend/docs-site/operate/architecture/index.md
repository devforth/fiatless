---
title: "Architecture"
---

# Architecture

How the parts of an install fit together, how money moves through them, and what the words on these pages mean.

## The parts {#parts}

```text
               API calls                     changes, with its key
your backend ─────────────▶   the api   ◀──────────────────────────  the console  ◀── operators
             ◀─────────────    │     │                                    │
               webhooks        │     └──── reads blocks, sends ────▶ your nodes
                               ▼                                          │
                           PostgreSQL  ◀───────────── reads ──────────────┘
```

- **The api** is one process: the merchant API, a scanner for each network, the lanes that confirm payments and sign
  payouts and sweeps, and the webhook sender. Only it holds the seeds.
- **The console** is the operators' web application. It reads the database with a role of its own, and asks the api for
  every change that moves money.
- **PostgreSQL** holds the ledger, what the scanners read, the evidence of every signature, and the rules no writer may
  break ([why there](money-rules.md)).

[What runs](../index.md#what-runs) says how the one image and the production composition run them.

## How money moves {#money-path}

**A customer address.** `createWallet` derives the next address from the network's seed. Fiatless then checks its
history on the node: only an address nobody used before is swept by itself.

**A payment.** The scanner reads every block from your node and keeps what it pays to your addresses. Once the payment
has the network's [confirmations](../run/confirmation-depths.md), the ledger is credited, once, and
`transaction.confirmed` is queued in the same database transaction. [Webhooks](../../webhooks/index.md) are delivered at
least once. If a reorg removes the payment, the credit is reversed and `transaction.reverted` is sent.

**A sweep.** A planner compares each customer address with the asset's
[sweep policy](../run/money-lanes.md#sweep-policies) and queues a transfer to the treasury. If the address cannot pay
the fee, the treasury sends it a gas top-up first. Bitcoin sends many customers' coins in one transaction.

**A payout.** `createPayout` records it, and [payout approval](../run/money-lanes.md#payout-approval) may hold it for a
person. The lane reserves the amount in the ledger, signs once, keeps the signed bytes, and only then sends them. When
the scanner sees the transaction with enough confirmations, the payout is settled. A reorg does not change its status:
Fiatless puts the transaction back where the network allows it.

**The checks.** Fiatless compares each address on chain with the ledger, the treasuries too, and shows any difference to
an operator. After a database restore, payouts, sweeps and new addresses wait until an operator accepts the
[recovery](../run/backups-and-recovery.md).

## Glossary {#glossary}

The console, the schema and the code still use some older names:

| Name | In the schema and the code | What it is |
|---|---|---|
| Family | `family` in the API | The kind of chain: EVM, Tron, Bitcoin, Solana or XRPL |
| Network | a blockchain: `blockchains`, `blockchain_id` | One chain the install runs, such as Sepolia or Nile. The API names it by `network_id` or its code |
| Chain | `chains` | What a network runs: Ethereum, BNB Smart Chain, Tron, Bitcoin, Solana, XRPL, or an EVM network you added |
| Chain id | `chain_id` | An EVM network's number, such as 11155111. On `blockchains` it names the network's chain instead |
| Asset | `chain_assets` | A coin or a token on one network |
| Customer address | a deposit wallet: `deposit_wallets` | An address made for one of your customers. The API calls it a wallet |
| Treasury | `wallet_meta` | The network's address that payouts leave from and sweeps arrive at |
| Withdrawal | `withdrawals` | Money the install sends: a payout, a sweep or a gas top-up, told apart by its kind |
| Payout | a withdrawal of kind `payout`; outbound | Money you send to an address you choose |
| Sweep | a withdrawal of kind `sweep` | Moves a customer address's money into the treasury |
| Gas top-up | a withdrawal of kind `gas_top_up` | Native coin the treasury sends to a customer address, so that its sweep can pay the fee |
| Ledger | `ledger_accounts`, `ledger_postings` | What the install holds and owes, per asset. Postings are only added; a mistake is reversed, never edited |
| Lane | a lane, a task | A loop that does one kind of work on a network, such as a scanner or a payout lane |
| Door | an operator action | An audited change an operator makes from the console or the command line |
| Set aside | quarantine: `lane_item_quarantine` | An item its lane stopped retrying. It waits for an operator |
| Case | an incident, a case | Something only an operator can decide, such as a deposit gap |
| Recovery | a recovery hold | After a restore, the hold on payouts, sweeps and new addresses until an operator accepts it |
| Confirmation policy | `confirmation_policies` | How many confirmations a network's payments need |
| Canonical | the scanner's view | The blocks the scanner holds as the chain's current history |
| Fence | a constraint, a trigger | A rule the database enforces by refusing a write |

[Known debts and roadmap](known-debts.md) says what Fiatless does not do yet.
