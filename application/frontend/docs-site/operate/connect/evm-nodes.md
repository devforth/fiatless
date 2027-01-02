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
| `eth_getBlockReceipts` | Receipts are read one by one. At the default rate the scanner then stops at a block of more than about 70 transactions |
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

## Ethereum changes on 26 January 2027 {#ethereum-january-2027}

On **26 January 2027 at 14:40 UTC** Ethereum gets new rules. The upgrade is called Glamsterdam. Sending ETH to an address
that was never used then takes about ten times more gas, and blocks may be more than three times bigger. BSC does not change that
day.

**Before that day:**

1. **Update Fiatless and set the gas limit.** Look at **Fee limits**, under **Details** on Ethereum's page. The gas must
   be 800,000 or more. An install first started on an earlier release still has 200,000: set 800,000 and
   [recreate the `api`](../install/configuration.md#apply-a-change), which reads the limits when it starts. With 200,000,
   ETH payouts to new addresses fail and most token sweeps stop.
2. **If you run your own node, update both of its programs:** the consensus client **before 7 January**, when another rule
   changes, and the execution client before the 26th. Take versions whose release notes name Glamsterdam, Gloas or
   Amsterdam on mainnet. If yours has none in time, use another client. If it has the other
   [trace method](#node-requirements), change it only when no deposit is confirming.
3. **If you use a provider, ask it:** "Are your Ethereum mainnet nodes ready for Glamsterdam?" Without a clear yes by 15
   January, move to another. If it has the other trace method, move only when no deposit is confirming.

**On that day:**

1. At 12:00 UTC switch **Auto sweep** off on Ethereum's page, and on again at 15:30. Payouts go on meanwhile. Sweeps
   already queued still go out: at 14:00 this query should return no rows. Leave any that are left: one that fails costs
   only its network fee.

   ```sql
   SELECT id, kind, status FROM withdrawals
    WHERE blockchain_id = '<network id>' AND kind <> 'payout'
      AND status IN ('queued', 'signing', 'broadcast', 'confirming');
   ```

2. After 14:45 UTC compare the hash of one new block on your node with a public explorer. They must be the same. If they
   are not, see [Your node was not updated in time](#ethereum-node-not-updated).

A send that was signed just before 14:40 can fail on chain: a payout to a new address, a token payout to an address that
holds none of the token, or a sweep's gas. Only the network fee is lost, and the amount comes back.

## Providers {#providers}

Prices were read on 2026-12-04. We have not run these on mainnet.

| Option | About a month |
|---|---|
| Your own node with its trace API on (Geth `--http.api eth,net,web3,debug`, or Erigon, reth or Nethermind with `trace`) | The server. Ethereum on Geth: 4 cores, 32 GB of RAM, a 4 TB NVMe disk. A BSC archive on Erigon: 16 cores, 128 GB of RAM, 10 TB of NVMe |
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
5. Send small test deposits and payouts.

After the first start, change the fee limits on the network's page: the settings no longer count. If the network later
takes [Ethereum's rules of January 2027](#ethereum-january-2027), raise its gas limit there first.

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
| `evm_node_slower_than_run` | No block finished in 8 seconds. Use a faster node, or give the api a faster processor |
| `evm_node_response_too_large` | The node, or a proxy in front of it, is broken. Use another |

To change the node, change its setting and recreate the api with `up -d --force-recreate api`. Never start the network
over to get past a wait: that skips blocks, with the deposits in them.

## Rare cases {#rare-cases}

### Your node was not updated in time {#ethereum-node-not-updated}

A node that missed [the change of 26 January 2027](#ethereum-january-2027) follows blocks that the rest of Ethereum does
not have. A payout can then look confirmed and never arrive.

**Do step 1 at once. Then ask your merchants which Ethereum payouts they repeated, and to repeat no more, confirmed or
failed, until you tell them to.** Do not pay one a second time by hand either. The first one can still arrive, and the
customer would be paid twice.

1. Stop Ethereum on every replica of the `api`: leave both `ETHEREUM_NODE_URL` and `ETHEREUM_NODE_URL_FILE` empty in its
   settings, and [recreate it](../install/configuration.md#apply-a-change). Do not empty the file itself: the api then
   does not start. The other networks go on. `/readyz` answers `degraded` and, with an `admin:metrics` key, names
   Ethereum.
2. Update the node. Wait until its newest block has the same hash as on a public explorer.
3. Switch **Hold sends** on, on the console's **Payouts** page (it takes `custom:payouts.hold`): a repeat that is
   already in the queue then waits. It holds new payouts and sweeps on every network until step 5.
4. Put the setting back and recreate the `api`. The scanner goes back over the wrong blocks to the last good one. A long
   way back takes it several runs, and there is nothing to set. Do not restart the `api` meanwhile: it would start over.
   - If the scanner halts, follow [A reorg deeper than the depth](../incidents/halted-scanner.md#reorg-past-depth).
   - If it waits as `evm_node_state_unavailable`, use an archive node until it has caught up.
5. Once the scanner has caught up, [check the payouts](#ethereum-payouts-after-wrong-blocks). Then switch **Hold sends**
   off, and tell your merchants which payouts they may repeat.

#### Check the payouts {#ethereum-payouts-after-wrong-blocks}

Take every payout of the network that became confirmed or failed since the first wrong or replaced block. Look its
`tx_hash` up on a public explorer, and trust only a finalized block. **A payout, its repeats and a payment by hand for
it are one debt: the merchant may repeat it only when none of them paid the customer and none can still arrive.** Tell
the merchant the result.

**Confirmed.** If the explorer does not know it, Fiatless sends it again by itself, but not one that you confirmed with
[**This transaction paid it**](../alerts/payouts.md#paid-by-reorged). If it does not arrive, see
[PayoutOffChain](../alerts/payouts.md#payoutoffchain). If it failed, press **It was not paid** on its page once Home
shows [`confirmed_payout_failed`](../alerts/payouts.md#treasuryincidentsunacknowledged).

**Failed.** Run [this query](../alerts/payouts.md#nonce-taken) with its id. No row means a wrong id.

- `failure_code` is `failed_by_operator`: first ask the person who ended it whether it was paid another way.
- `tx_hash` is empty: it was never signed, so it cannot arrive.
- The transaction paid the customer: they have the money
  ([FailedPayoutLanded](../alerts/payouts.md#failedpayoutlanded)).
- The transaction failed, or moved no money: it cannot arrive any more.
- The explorer does not know it: it can still arrive, until a finalized block holds another transaction from the
  treasury with the same `nonce`. Check that this one did not pay the customer.

**Still waiting.** Before you switch **Hold sends** off, end every waiting payout whose debt another payment paid or can
still pay. If its page says **Looks paid by** and that transaction paid the debt, press **This transaction paid it**
with that hash. Otherwise press **Reject**, or **It was not paid** once it is an hour old. If a payout and its repeat both
wait, keep one. If only an earlier failed payout can still pay the debt, you can leave the repeat: its page says **An
earlier payout may still arrive**, and [it waits](../alerts/payouts.md#repeat-waits) until that one no longer
can. A repeat that was already sent cannot be stopped.

**Empty nonce.** A failed payout that the explorer does not know holds every later one. Unless you paid a customer by
hand at its nonce ([PayoutOffChain](../alerts/payouts.md#payoutoffchain)), press **Fill empty nonce** on the page of the
next payout ([how](../alerts/payouts.md#payoutnotonchain)): at once if a repeat was already sent, otherwise after
**Hold sends** is off. The button shows once that payout is an hour old, and at once on the page of a repeat that waits
for the failed one. If there is no later payout, make a small one to a wallet of your own outside Fiatless. If there is
no button, escalate it to whoever owns the deployment's funds. Once a finalized block holds the fill, the failed payout
cannot arrive any more: tell the merchant.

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
