---
title: "Nodes"
---

# Nodes

Fiatless reads each network through one node or provider, the one its setting names, and believes what that node
says. Every credit, every `transaction.confirmed` event and every payout outcome is only as honest as that node. This
page says what each network asks of its node, what Fiatless checks anyway, how start tells you that a node or a plan
cannot serve it, and how to choose.

## What each network needs {#what-each-network-needs}

A network runs when its wallet seed is set. Its node setting is then required: empty, the network is left out and
`/readyz` names the setting (Tron alone has a default node, TronGrid's public endpoint, which cannot follow mainnet:
see [Tron](tron.md#trongrid-credits)).

| Network | Settings | What its node must answer | Page |
|---|---|---|---|
| Ethereum, BSC | `ETHEREUM_NODE_URL`, `BSC_NODE_URL` | Full blocks, their receipts, a trace method, state at the confirmed block | [EVM nodes](evm-nodes.md) |
| Networks added from the console | The variable its node profile names | The same as Ethereum | [EVM nodes](evm-nodes.md#dynamic-networks) |
| Tron | `TRON_NODE_ADDRESS`, `TRON_NODE_TLS`, `TRON_API_KEY`, `TRON_API_KEY_HEADER` | java-tron's gRPC with constant calls and internal transactions; Tronscan for the treasury | [Tron](tron.md) |
| Bitcoin | `BITCOIN_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL` | Bitcoin Core 25.0 or later, not pruned past the scan; an Esplora index of the same network | [Bitcoin](bitcoin-solana-xrpl.md#bitcoin) |
| Solana | `SOLANA_NODE_URL` | Finalized blocks, a 64-slot `getBlocks` span, transaction version 1 | [Solana](bitcoin-solana-xrpl.md#solana) |
| XRPL | `XRPL_NODE_URL` | A rippled that names its network, validated ledgers and `simulate` | [XRPL](bitcoin-solana-xrpl.md#xrpl) |

Each chain's page lists the providers whose plans have what it needs, what such a plan costs a month, and the exact
lines to set. As a yardstick: the scanners of all six networks make about 38 million request units a month on
Chainstack's pricing, which its Pro plan covers at $199 a month (read 2026-12-04), provided its nodes answer what each
page lists; your own nodes cost their servers instead. Nodes are most of what an install costs to run, which is why a
hosted payment processor's fee of 0.5 to 1% is cheaper below roughly $10,000 to $20,000 of payments a month.

Every price on these pages comes from the vendor's own pricing page, on the date beside it. We have not bought those
plans to try them: check a plan with what each page says to check before you rely on it.

## What Fiatless believes {#trust-model}

Fiatless reads no second node to compare a node with: reading several nodes and checking them against each other is
planned for a later release. So run your own nodes where you can, on a network you control. Where you cannot, use a
reputable provider's paid plan over `https://`. Never point a mainnet install at a free public endpoint: it is
rate-limited, often pruned and untraced, run by someone you have no agreement with, and its operators say it is not
for production.

### What it takes from the node

- Every block, every transaction in it and the transaction's outcome: its status, logs, internal transfers and
  balance changes. Each deposit is credited from these.
- How deep or final a block is: the head, and on EVM the safe and finalized tags when a policy uses them.
- The balances, nonces, sequences and coins that payouts and sweeps are planned against, and the treasury's custody
  readings.
- Fee quotes and dry runs.
- Whether a payout landed.

### What it checks anyway

These checks need no second source:

- **The network.** At every start each network asks its node which network it serves (the EVM chain id; the Bitcoin,
  Tron and Solana genesis; XRPL's network id) and is left out, named in `/readyz`, when the answer is another network.
- **The plan.** At start each network asks for the capabilities a plan most often lacks, and names a missing one in
  one plain line ([What start checks](#start-checks)).
- **Its own decoding.** Fiatless decodes what the node sends with its own decoder, Tron's protobufs as java-tron reads
  them, and credits only the assets you listed.
- **Bounded reading.** Each answer is read under a size limit and each read under a time limit; an answer that stops
  arriving is cut off and asked again.
- **Its own signatures.** Fiatless signs every payout and sweep itself. A node cannot change a signed transaction's
  destination or amount, and an EVM signature carries its chain id, so it is valid on one network only.
- **Fee ceilings.** A payout never pays more fee than its ceiling allows, whatever the node quotes: each EVM network's
  fee limits (its console page), `TRON_OUTBOUND_FEE_LIMIT_SUN`, `BITCOIN_OUTBOUND_MAX_FEE_RATE`, XRPL's fixed
  `XRPL_OUTBOUND_FEE_DROPS` and Solana's 5000-lamport base fee.
- **Transport.** See [Transport](#transport). No client follows a redirect: a URL that redirects fails every call
  with `refused redirect` rather than reach another server.

### What a lying node can do

A node that is wrong, compromised, or reached through someone who can change its answers (any hop on a plain
`http://` connection) can:

1. **Credit money that never arrived.** It can invent a transaction to a customer address, or raise the amount of a
   real one. Fiatless credits it and tells the merchant `transaction.confirmed`, and the custody readings, which come
   from the same node, agree. It shows only when a sweep or payout tries to spend coins that are not there and the
   network refuses it.
2. **Hide money that did arrive.** It can leave a transaction out, so the customer is not credited. Deposit
   reconciliation compares each customer address's balance with what was credited and raises the difference as
   [DepositGapsOpen](../alerts/deposits.md#depositgapsopen), but on every family except Bitcoin, whose balances come
   from the Esplora index, it asks the same node, so a node that lies consistently passes it.
3. **Confirm too early.** It can report a depth or a finality the chain never reached.
4. **Make payouts cost more or wait.** It can quote fees up to your ceilings, refuse to relay a payout, or answer
   slowly.
5. **Misreport a payout.** It can hide a payout that landed or report one as failed, so its amount goes back to the
   balance and the merchant may request it again: the same money paid twice. On Tron an expired payout is signed again
   only once Tronscan, a second source, also shows the first send absent.
6. **Stop a network.** It can answer wrongly, slowly or hugely, so the network's scanner waits on one block, named in
   `/readyz`, and its payouts and sweeps wait with it.

What each family takes on the node's word, beyond that list:

| Family | Taken on the node's word |
|---|---|
| EVM (Ethereum, BSC, console-added networks) | A transaction's sender, recipient, value, logs and traced internal transfers. |
| Tron | Each transaction's result: its logs, internal transactions and fee. Which block is solidified. |
| Bitcoin | The coins each input spends, their values and addresses (Bitcoin Core's `getblock` at verbosity 3). Each block is held to its own proof: its header hashes to the hash the node named and meets the work its bits claim, within a retarget period's bounds, and its transactions' bytes hash to their ids and to the header's merkle root, so on mainnet a node cannot invent a block. The Esplora index only names which blocks touched an address; their contents come from the node. Every signature of the two own address types, p2tr (the default) and p2wpkh, commits to the amount it spends, so a node that understates a coin cannot make Fiatless sign the difference away as fee. |
| XRPL | Which ledgers are validated, and each transaction's metadata: the balance changes deposits are read from. A payout's last ledger starts at the node's validated ledger, never below the last ledger the scanner read and never more than 20 past it, so a node cannot keep a signed payout alive past what the scanner will read. |
| Solana | Which blocks are finalized, and the balances before and after each transaction the node renders: SOL and token deposits are read from them. A payout is signed under a blockhash the scanner read, its expiry counted from that block's height, and a dropped send is proven absent only once the scanner has read 32 blocks past its expiry, so a node cannot shorten a payout's life into a second send. |

### Known limits {#known-limits}

These checks are not in this release. Each one leaves a lie a node could tell that nothing here catches; your own node
on a network you control is what protects you meanwhile.

| What is not checked | What a lying node could do |
|---|---|
| An EVM block's transactions and receipts against the header's transactions and receipts roots. | Turn a real transaction into a credit under a genuine block, by rewriting its recipient or value. |
| A Tron block's transactions against the header's transaction root, and the block id against the header. | Add a transaction to a real block, or leave one out. |
| Tron logs and internal transactions, XRPL metadata and Solana balance changes against anything but the node. | Credit an effect the chain never had under a genuine block id. |
| A Count of an EVM treasury against a state proof (`eth_getProof`). | Make a Count take a balance the treasury does not hold, which then posts as a credit the person who counted approves. |
| Signet block signatures, and testnet4's exact retarget rule. | Invent signet or testnet4 blocks; work on test networks is cheap anyway. Mainnet blocks are held to their work. |
| The values of the coins a Bitcoin input spends against the transactions that created them. | Misstate what a sender's input was worth. Signatures still commit to the amounts, so no coin of yours is signed away. |
| A chain of Solana blocks against the cluster's votes. | Serve made-up blocks that link to each other by parent. |
| The age of a Solana blockhash a payout is first signed under, when the scanner's stored head is old. | Make a payout fail and wait as expired; it is never sent twice. |

## Your own node or a provider {#own-node-or-provider}

| Option | Fits when | Trade-offs |
|---|---|---|
| Your own node, on your own network | You can run it: Ethereum, Tron, Bitcoin and XRPL nodes fit one server each | The strongest answer to every limit above, and no plan to outgrow. Disk, sync time and on-call care are yours. |
| A provider's paid plan over `https://` | Solana and BSC, whose nodes need hardware few hosts have, or any network you cannot run | Fast to start. Its plan decides what it answers and how fast: check it with this page before you buy. It sees every address you ask about. |
| A free public endpoint | Never on mainnet; a test network at most | Rate-limited, often pruned and untraced, and nobody owes you anything. |

Get these in writing from a provider, for each network:

- **What it answers.** Traces and receipts by block on EVM; constant calls and internal transactions on Tron; the
  spans and versions Solana's scanner asks for; `simulate` on XRPL. Each chain's page lists them.
- **How far back.** State and receipts as old as your longest outage: a scanner that falls behind what its node keeps
  waits until a node serves those blocks.
- **What happens past the quota.** Requests over the plan are billed, never refused: a refused request holds the
  scanner, and with it every payout and sweep on that network.
- **A key for this install alone,** over `https://`.

One node per network. Name a second provider in your runbook for a manual switch, but never put a load balancer over
several providers in front of one network: two node implementations can number an internal transfer differently, and
the number is part of how Fiatless tells one payment from another.

### Your own resolvers {#resolvers}

A DNS answer you do not control can send a node setting elsewhere: a national blocklist once answered a public BSC
testnet hostname with a sinkhole, and only the identity check kept that network from reading another chain. Run your
own resolvers or point each setting at an address you control, and alert on
[ReplicaNotReady](../alerts/readiness.md#replicanotready) so a network left out pages someone.

## Set it up {#set-it-up}

A node URL often carries its key in its path or query, so treat it as a secret: write it in a file and name the file
in the setting's `_FILE` form, such as `ETHEREUM_NODE_URL_FILE`, which keeps it out of `docker inspect`
([Secrets](secrets.md)). Every setting whose name ends in `_URL`, `_API_KEY` or `_PASSWORD` has that form;
`TRON_NODE_ADDRESS` does not, and needs none, since Tron's key travels in `TRON_API_KEY`.

```sh
ETHEREUM_NODE_URL_FILE=/run/secrets/fiatless_api/ethereum-node-url
BSC_NODE_URL_FILE=/run/secrets/fiatless_api/bsc-node-url
```

Each network's requests per second are shared by its scanner, payouts and sweeps, on each replica: set the plan's rate
divided by your replicas.

| Setting | Default | Covers |
|---|---|---|
| `ETHEREUM_RPS` | 10 | Ethereum's node |
| `BSC_RPS` | 10 | BSC's node; set at least 20 ([EVM nodes](evm-nodes.md#rate-and-latency)) |
| `TRON_RPS` | 10 | Tron's node, and its WalletSolidity service again |
| `TRONSCAN_RPS` | 5 | Tronscan |
| `SOLANA_RPS` | 5.8 | Solana's `getBlock`, and the same again for its other calls |
| `XRPL_RPS` | 10 | XRPL's node |
| `BITCOIN_HISTORY_INDEX_RPS` | 2 | The Esplora index |

A network added from the console takes its rate from its node profile. Settings are read once, at start: after a
change, recreate the api (`up -d --force-recreate api`); a restart can keep the old values.

## Transport {#transport}

On mainnet every node, index and explorer URL is `https://`, or plain `http://` with no query to `localhost` or a
literal loopback or private IP address. A host name is not one, a compose service name included: give a Bitcoin Core
node, which speaks plain HTTP, as a private IP or put it behind TLS. Tron's gRPC to a public host needs
`TRON_NODE_TLS=true`, and `TRON_API_KEY` is refused over a channel without TLS on every network. A setting that breaks
the rule leaves its network out, named in `/readyz`.

This is the one rule in this release that holds on mainnet and not on test networks, where plain `http://` to a
public host is accepted. Use TLS on a test network anyway: over plain HTTP any hop can read the provider key and change
what is credited.

## What start checks {#start-checks}

Each network, at every start, before it writes anything:

1. Asks its node which network it serves, and leaves the network out when the answer is another one.
2. Asks for the capabilities a plan most often lacks, and says in one plain line what is missing and what to pick,
   never the provider's own error:

| Network | Asked at start | When the plan lacks it |
|---|---|---|
| EVM | A trace of the head block, with `debug_traceBlockByNumber` and then `trace_block`, on a network that has not recorded its method yet | The network composes, and no block with transactions is committed until the node answers one. `/readyz` says: `network eip155:<id>: the node answers no trace call (debug_traceBlockByNumber with callTracer, or trace_block), so its scanner commits no block with transactions: pick a node plan that has it or run your own node (evm_node_no_trace_method)`. |
| EVM | `eth_getBlockReceipts`, at the first block with transactions | Receipts are read one call per transaction, and a busy network can fall behind; a warning says so and what to pick. |
| Solana | `getBlocks` over 64 slots below the finalized head | Solana is left out: `the Solana node at SOLANA_NODE_URL refuses getBlocks over 64 slots, which the scanner needs to prove a skipped slot empty: pick a node plan that allows that span or run your own node`. |
| Tron | `GetNodeInfo` | A node reporting `vm.supportConstant` false leaves Tron out, naming the flag; a node that does not answer composes, and `/readyz` names the flag unconfirmed. |
| Bitcoin | `getnetworkinfo`, `getblockchaininfo` | A node older than Bitcoin Core 25.0, or pruned past where the scan resumes, leaves Bitcoin out. |
| XRPL | `server_info` | A rippled that does not name its network leaves XRPL out, naming rippled.cfg's `[network_id]`. |

Only an answer that says the method or span is not served decides: a timeout, a rate refusal, a dropped connection or
a refusal that names no method says nothing of the plan, and the network goes on. An EVM node that refuses the trace
with a bare 403 decides nothing at start: the scanner asks again at the first block with transactions, and waits
there as `evm_node_trace_refused` until the node answers a trace
([Waiting on the node](evm-nodes.md#waiting-on-the-node)).

Two things start does not check, so only these pages cover them. It reads the version Bitcoin Core reports, not
whether a hosted Bitcoin RPC answers `getblock` at verbosity 3: a plan that does not holds Bitcoin's scanner on the
first block it reads ([When a node fails](#when-it-fails)). Nor does it ask a hosted Esplora index for its limits: one
past them answers 429, and what asks it waits and asks again, so a new customer address is not swept automatically
until its first check passes, and
[DepositReconciliationReadsFailing](../alerts/deposits.md#depositreconciliationreadsfailing) fires if the reads keep
failing.

A network left out at start is named by the api's `chain did not compose` error line and by `/readyz`'s `chains`
check, which answers degraded while it lasts. The api tries to compose it again 15 seconds later, then less often, up
to every 5 minutes; once a retry composes it, the api exits with code 75 so that it starts again with every network.
A network nothing ever runs is under [A network nothing runs](../install/deploy.md#a-network-nothing-runs).

## A node reset below the checkpoint {#node-reset}

A test network is sometimes reset: its chain starts again from a new genesis, or the node you point at resyncs onto
another chain. Its head is then far below the block Fiatless last read, past the deepest rewind the scanner follows,
on blocks this network never committed. The scanner halts instead of rewinding: `/readyz` names the network with
`node_head_below_checkpoint`, [ScannerHalted](../alerts/scanners.md#scannerhalted) fires, and the network's page in
the console says that its node no longer has the chain this network was read on, so nothing moves on it.

- **The node is still syncing, or on the wrong network.** Fix the node, then
  [clear the halt](../incidents/halted-scanner.md#clear-the-halt).
- **The test network itself was reset.** On the network's page, select **Start this network over with this seed**,
  type the network's name as the dialog shows it and a reason, and confirm. Back up the database first. It removes the
  network's customer addresses, payments, payouts, sweeps, ledger and readings, and keeps its configuration: its
  listed assets, policies, treasury binding and address index, so no customer address is issued twice. Then recreate
  the api; the network scans from its node's head. Coins at the old addresses stay where they are, and your
  integration must create new customer addresses on that network. It needs the `custom:treasury.rebind` permission,
  which only the security_admin role holds until a role is granted it, and is refused while a payout or sweep on the
  network is unfinished. Through the API it is `POST /api/v1/admin/treasury-bindings/{id}/start-over` under the
  `admin:chains` scope.

A mainnet chain does not reset. On mainnet the same halt means a node on another chain: fix the node, never start the
network over.

## When a node fails {#when-it-fails}

A node that cannot serve the next block holds its network's scanner on that block, and the network's payouts and
sweeps wait with it; nothing is skipped. `/readyz` names the wait under `money_lanes`, and `task_health.last_error`
names the call. What each wait means and what to do is under [Waiting on the node](evm-nodes.md#waiting-on-the-node)
for EVM, and under [Node outages](../incidents/node-outages.md) for every network.
