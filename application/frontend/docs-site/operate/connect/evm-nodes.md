---
title: "EVM nodes"
---

# EVM nodes

What the nodes of Ethereum, BSC and any other EVM network must answer, which plans do, and what to do when a node falls
short. What Fiatless believes of a node is under [Nodes](nodes.md#trust-model).

## What the node must answer {#node-requirements}

The scanner reads every block in full and in order: the block, its receipts and its traces.

| The node answers | Without it |
|---|---|
| `eth_chainId` with the network's chain id | The network is left out at start |
| `eth_getBlockByNumber` with full transactions | The scanner waits on the block |
| `eth_getBlockReceipts` | Receipts are read one by one, and a busy network falls behind |
| `debug_traceBlockByNumber` with `callTracer`, or `trace_block`. Coins that a smart wallet or contract sends show only in traces | The scanner waits at the first block with transactions, on a test network too |
| `debug_traceTransaction` and `debug_traceCall`, or `trace_transaction` and `trace_call` where it answers `trace_block` | The scanner stops at [a block its node cannot trace](#untraceable-block) |
| State and receipts as old as your longest outage | After an outage the scanner waits until a node serves those blocks. A new customer address whose first state the node has dropped is credited, but not swept until a node that has it answers |

**Ethereum** runs on a full node, which keeps about 25 minutes of state: enough for an outage of about 12 minutes. **BSC
needs an archive node**, or a plan that traces blocks as old as your longest outage: a full node keeps under a minute.

Keep one node implementation per network. The two trace methods number internal transfers differently, so move to a node
that answers the other method only when no deposit is confirming.

### Rate and latency {#rate-and-latency}

The scanner needs about three requests a block. `ETHEREUM_RPS`, `BSC_RPS` or `EVM_8453_RPS` (for chain 8453) set the
rate, 10 unless set, on each api replica:

| Network | Rate |
|---|---|
| Ethereum, or a network with a block every 2 seconds, such as Polygon or Optimism | 10, the default |
| BSC | 25 |
| Base, Arbitrum | 45 or more, with a confirmation count of at least 64 |

Each call on a full block must answer well under 0.7 seconds on BSC.

## Providers {#providers}

Prices were read on 2026-12-04. We have not run these on mainnet.

| Option | About a month |
|---|---|
| Your own node with its trace API on (Geth `--http.api eth,net,web3,debug`, or Erigon, reth or Nethermind with `trace`) | The server. Ethereum on Geth: 4 cores, 16 GB of RAM, a 2 TB SSD. A BSC archive on Erigon: 16 cores, 128 GB of RAM, 10 TB of NVMe |
| [Chainstack](https://chainstack.com/pricing/), Growth plan or higher; its free plan has no traces | About $125 for Ethereum and BSC together, extra units included |
| A free public endpoint | Test networks only: few trace |

These test nodes traced in September 2026: BSC testnet's `data-seed-prebsc-1-s1.bnbchain.org:8545` (at most
`BSC_RPS=25`), PublicNode's BSC testnet, Base Sepolia and OP Sepolia, and ethpandaops' Sepolia RPC.

```sh
ETHEREUM_NODE_URL_FILE=/run/secrets/fiatless_api/ethereum-node-url
BSC_NODE_URL_FILE=/run/secrets/fiatless_api/bsc-node-url
BSC_RPS=25
```

## Any other EVM network {#dynamic-networks}

One setting and a new api container add any EVM network, on mainnet and testnet alike. The number is its chain id, here
Base's:

```sh
EVM_8453_NODE_URL=https://REPLACE-WITH-YOUR-BASE-NODE
```

| Optional setting | What it sets | Unset |
|---|---|---|
| `EVM_8453_NAME`, `EVM_8453_SYMBOL` | The network's name and its native coin's symbol | `EVM-8453` |
| `EVM_8453_EXPLORER_URL` | Transaction links, such as `https://basescan.org/tx/{{tx_id}}` | No links |
| `EVM_8453_RPS` | Requests a second to its node | 10 |
| `EVM_8453_MAXIMUM_GAS_LIMIT`, `EVM_8453_MAXIMUM_FEE_PER_GAS_ATOMIC`, `EVM_8453_MAXIMUM_TOTAL_FEE_ATOMIC` | Its first fee limits, the last two in wei. Set all three or none | It takes deposits, and pays and sweeps nothing |

It runs on Ethereum's seed, `ETHEREUM_WALLET_MNEMONIC`, so its treasury and customer addresses are Ethereum's
([One seed on several networks](#one-seed)).

### Add one {#add-a-network}

1. Check that the node answers everything in [What the node must answer](#node-requirements).
2. Read the chain's facts. Its native coin must have 18 decimals. Its block gas limit must stay below about 250M. Its
   confirmation count is 12 until you change it on the network's page: give a chain with blocks faster than a second at
   least 64.
3. Set its settings on the api and create the container again
   ([Applying a change](../install/configuration.md#apply-a-change)).
4. Check that `/readyz` answers `ready`, that the network's page shows its last block moving, and that its treasury is
   the one your own tools derive ([Treasuries](../install/launch-checklist.md#bind-treasuries)).
5. Send small test deposits and payouts. No network added this way has run on mainnet yet.

After the first start, change the fee limits on the network's page: the settings no longer count.

To remove a network, delete its settings, create the api's container again, then
[retire it](../install/deploy.md#a-network-nothing-runs). Its addresses are then no longer watched.

### One seed on several networks {#one-seed}

Networks on one seed hand out the same addresses, so they share one counter: an address belongs to one customer on one
network. A payment sent to it on another of these networks credits nobody. The coins stay at the address until you move
them by hand with the seed.

## Waiting on the node {#waiting-on-the-node}

A node that cannot serve the next block holds the scanner on it. Nothing is skipped, and the network's payouts and
sweeps wait too. `/readyz`, read with an `admin:metrics` key, names the wait. It ends by itself once a node serves the
block.

| Wait | What to do |
|---|---|
| `evm_node_state_unavailable`, `evm_node_history_unavailable` | The block is older than what the node keeps. Point the network at an archive node |
| `evm_node_no_trace_method`, `evm_node_trace_refused` | Use a plan or a node that answers a trace method |
| `evm_node_trace_failed` | See [A block its node cannot trace](#untraceable-block) |
| `evm_node_slower_than_run` | No block finished in 8 seconds. Use a faster node |
| `evm_node_response_too_large` | The node, or a proxy in front of it, is broken. Use another |

To change the node, change its setting and recreate the api with `up -d --force-recreate api`. Never start the network
over to get past a wait: that skips blocks, with the deposits in them.

## Rare cases {#rare-cases}

### A block its node cannot trace {#untraceable-block}

`evm_node_trace_failed`: the node served the block, then not its trace. A transaction can be made that no node can trace.
The scanner goes on by itself: on Ethereum about 5 minutes after such a block was made, on a network with a block every 2
seconds after about 3.

Once 12 blocks lie above it, or the network's confirmations when they are fewer, the scanner traces the block's
transactions one by one. One that fails in three rounds, 30 and 60 seconds apart, is read without its internal transfers.
A failure counts only once the node has traced an empty test call after it, and one answer is enough to keep the
transfers; between the rounds the whole block is asked again too.

Its own transfer, its token payments and its fee are always kept. The log names it at `WARN`, and the Audit log shows
**Passed an untraceable block**. If a contract paid a customer address inside it,
[DepositGapsOpen](../alerts/deposits.md#depositgapsopen) shows the sum for you to credit; a sum it paid the treasury
shows on Home, for **Count**. An honest transaction can end the same way on a node too slow to trace it for 2 minutes.

Act only when the wait goes on:

- After 30 minutes it still waits on the same block with `evm_node_trace_failed`, and the api's log does not say that
  some of its transactions traced (such as `12 traced`): the node traces nothing, or its plan lacks a method. Point the
  network at another node. A block of ten or more transactions of which none traces waits an hour for you to do it.
- It turns into `evm_node_state_unavailable`: the node no longer holds the block's state. Point the network at an
  archive node.

Someone can put such transactions in block after block. A full node then drops the state of a block before the scanner
reaches it, and only an archive node goes on: there the scanner reads every block, but it falls far behind while that
lasts. Deposits, payouts and sweeps of that network wait until then.

### A gap no node serves {#reanchor}

When no node you can reach serves the missed blocks, `reanchor` moves the scanner to a finalized block and skips the gap.
It does so only when an archive node on another host proves that nothing of this install moved in it:

```sh
FIATLESS_ARCHIVE_URL_FILE=<a file on this host that holds the archive's URL> \
  fiatless-cli reanchor -network <uuid> -anchor <finalized block> -log-span <the provider's eth_getLogs range> \
  -operator <you> -reason "<what wedged it, and why the gap may be skipped>"
```

Never use it while a node that serves the gap is within reach, or for a scanner that is only behind.

### Heads out of order {#heads-out-of-order}

A load-balanced pool can answer the latest, safe and finalized blocks from different nodes. The log then says
`the node answered its latest, safe and finalized blocks out of order`. A few lines an hour are harmless. One a minute
means the endpoint keeps doing it: point the network at another.

### When the database is the slow part {#database-waits}

`its write did not finish inside the scanner's 15s lease` or `confirmation write outlasted its lease` names the database,
not the node. The write is rolled back whole and tried again with more time. If it keeps failing, find what holds the
database:

```sql
SELECT pid, state, wait_event_type, wait_event, now() - xact_start AS open_for, left(query, 120) AS query
  FROM pg_stat_activity
 WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
 ORDER BY xact_start;
```

End a session that should not be there with `SELECT pg_cancel_backend(<pid>)`, then `SELECT pg_terminate_backend(<pid>)`.
Otherwise the database is short of CPU or I/O, or too far away.

### What no node shows: permits {#permits}

A token permit (EIP-2612) is signed off chain, so no check can see one. Anyone who ever held your seed could have signed
one for any of its addresses, and can use it later to move the tokens. Generate every seed fresh and offline
([Custody](../security/custody.md#make-a-seed)).
