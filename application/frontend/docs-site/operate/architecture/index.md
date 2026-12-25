---
title: "Architecture"
---

# Architecture

How the parts of an install fit together, how money moves through them, and the words the console, the logs and these
pages use for each thing. [Why the money rules live in PostgreSQL](money-rules.md) gives the reason behind the design,
and [Known debts and roadmap](known-debts.md) says what it does not do yet.

## The parts {#parts}

```text
               API calls                     changes, with its key
your backend ─────────────▶   the api   ◀──────────────────────────  the console  ◀── operators
             ◀─────────────    │     │                                    │
               webhooks        │     └──── reads blocks, sends ────▶ your nodes
                               ▼                                          │
                           PostgreSQL  ◀───────────── reads ──────────────┘
```

- **The api** is one process: the merchant API, a scanner per network that reads every block from your node, the
  lanes that confirm payments and sign payouts and sweeps, and the webhook sender. It is the only part that holds the
  seeds. The same binary runs `fiatless migrate` and the operator commands.
- **The console** is the operators' web application. It reads the database as a role of its own and asks the api,
  with a key of its own, for every change that moves money. Each door it offers writes its audit row before it acts.
- **PostgreSQL** holds the ledger, the chain events the scanners kept, each payout's signing evidence, and the rules no
  writer may break ([Why the money rules live in PostgreSQL](money-rules.md)).

[What runs](../index.md#what-runs) says how the one image and the production composition run these parts.

## How money moves {#money-path}

**A customer address.** `createWallet` derives the next address from the network's seed and path and records it in
`deposit_wallets`. The install then reads the address's earlier history from the node: an address nothing used before
Fiatless made it is swept by itself, and one used before is credited as usual but never swept automatically
([Payouts and sweeps](../run/money-lanes.md)).

**A payment.** The network's scanner reads each block from your node, keeps it as the chain's current history, and
decodes what it pays to the install's addresses into chain events and effects, with one decoder per family. The
confirmation worker counts each payment's confirmations against the network's confirmation policy
([Confirmation depths](../run/confirmation-depths.md)). At the policy it posts the credit to the ledger, once, and
writes `transaction.confirmed` to the outbox in the same transaction; the webhook sender delivers each outbox event at
least once, retrying while your endpoint does not take it ([Receive events](../../webhooks/index.md)). A reorg that
removes the payment reverses the posting and sends `transaction.reverted`.

**A sweep.** A planner compares each customer address's confirmed balance with the network's sweep policy and queues
a withdrawal of kind `sweep` from the address to the treasury, with a gas top-up first when the address cannot pay its
own fee. Sweeps then run on the same lanes as payouts. Bitcoin is the exception: its coins are consolidated in runs of
their own, which spend many coins into the treasury at once.

**A payout.** `createPayout` writes a withdrawal of kind `payout`; payout approval may hold it for a person first
([Payout approval](../run/money-lanes.md#payout-approval)). The family's lane claims it under a lease, reserves its
amount against the treasury's posted balance, and signs it once, with what only one send may use: an EVM nonce, an
XRPL sequence, Bitcoin coins. It records the signed transaction before it broadcasts it. The scanner's sighting of that
transaction at the network's depth settles the payout. A reorg changes no payout's status: the gateway puts the
transaction back on the chain where the network allows it. `payout.*` events report each step.

**The checks.** Deposit reconciliation reads every customer address on chain and compares it with the ledger, so money
no decoder understood becomes a case for an operator, never a silent loss. Treasury custody does the same for each
treasury. After a database restore, a recovery holds payouts, sweeps and new addresses until an operator accepts it
([Backups and recovery](../run/backups-and-recovery.md)).

## Where the rules live {#rules}

The api decides what to do next; PostgreSQL refuses what must never happen, whoever writes. A payment is credited at
most once, nothing is reserved past the posted balance, a signed transaction is never edited, and no nonce or sequence
is allocated twice. Unique keys, row locks and triggers hold these against every writer: the console, the command
line, a person in `psql`, and an older release running beside a newer one during a deploy. Each function, view and
trigger names the rule it holds in its header and in its catalog comment, so `\df+` in `psql` shows it.

## Glossary {#glossary}

One name per concept on these pages and in the API. The console and the code still use some older names; the second
column gives them.

| Name | In the schema and the code | What it is |
|---|---|---|
| Family | `family` in the API | The kind of chain: EVM, Tron, Bitcoin, Solana or XRPL. Each has one decoder and one payout lane. |
| Network | a blockchain: `blockchains`, `blockchain_id` | One chain the install runs, such as Ethereum's Sepolia or Tron's Nile. The API names it by `network_id` or its code. |
| Chain | `chains` | What a network runs: Ethereum, BNB Smart Chain, Tron, Bitcoin, Solana, XRPL, or an EVM network you added. Its code is the network's code in the API. |
| Chain id | `chain_id` | An EVM network's EIP-155 number, such as 11155111. In the schema, `chain_id` on `blockchains` names the network's chain instead. |
| Asset | `chain_assets` | A coin or a token on one network: the native coin, or a contract token such as USDT on Tron. |
| Customer address | a deposit wallet: `deposit_wallets` | An address the install derived for one of your customers. The API calls it a wallet. |
| Treasury | `wallet_meta` | The network's address that payouts leave from and sweeps arrive at. |
| Withdrawal | `withdrawals` | Money the install sends: a payout, a sweep or a gas top-up, told apart by its kind. |
| Payout | a withdrawal of kind `payout`; outbound | Money you send to an address you choose. |
| Sweep | a withdrawal of kind `sweep` | Moves a customer address's money into the treasury. |
| Gas top-up | a withdrawal of kind `gas_top_up` | The network's coin the treasury sends to a customer address so that its sweep can pay its fee. |
| Ledger | `ledger_accounts`, `ledger_postings` | What the install holds and owes, per asset: append-only postings, each posted exactly once and undone by a reversing one, never edited. |
| Lane | a lane, a task | A loop that works one kind of item on a network: a scanner, the confirmation worker, a payout lane. |
| Door | an operator action | An audited change an operator makes from the console or the command line, such as failing a payout or accepting a recovery. |
| Set aside | quarantine: `lane_item_quarantine` | An item its lane stopped retrying after it failed the same way several times. It waits for an operator. |
| Case | an incident, a case | Something only an operator can decide: a deposit gap, a failed payout that landed, a send that never landed. |
| Recovery | a recovery hold | After a restore, the hold on payouts, sweeps and new addresses until an operator accepts what the restored copy lacks. |
| Confirmation policy | `confirmation_policies` | How many confirmations a network's payments need before they count. |
| Canonical | the scanner's view | The blocks the scanner holds as the chain's current history; a reorg replaces some of them. |
| Fence | a constraint, a trigger | A rule the database enforces by refusing a write. |
