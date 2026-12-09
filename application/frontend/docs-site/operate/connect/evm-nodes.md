---
title: "EVM nodes"
external: [BASE_WALLET_MNEMONIC, BASE_NODE_URL, BASE_WALLET_MNEMONIC_FILE, BASE_NODE_URL_FILE]
---

# EVM nodes

Ethereum, BSC and the networks added from the console: what their nodes must answer, which plans do, what that costs,
and what the scanner waits on when a node falls short. What Fiatless believes of a node is under
[Nodes](nodes.md#trust-model).

## What the node must answer {#node-requirements}

The scanner reads every block in full and in order: the block with its transactions, its receipts and, for a block
with transactions, its traces. A trace replays the block against the state before it, so the node must still hold
that state when the scanner gets there.

| The node answers | Why | Without it |
|---|---|---|
| `eth_chainId` with the network's chain id | Proves the node serves this network | The network is left out ([A node on another chain](#chain-id-stop)). |
| `eth_getBlockByNumber` with full transactions | Every deposit is read from the block | The scanner waits on the block. |
| `eth_getBlockReceipts` | A block's receipts in one call | Receipts are read one call per transaction, and a busy network falls behind; a warning names it. |
| `debug_traceBlockByNumber` with `callTracer`, or `trace_block` | Native coin a contract sends a customer (Safe, ERC-4337 and other smart wallets) shows only in traces | No block with transactions is committed: the scanner waits as `evm_node_no_trace_method`. This holds on test networks too, so pick a test RPC that traces. |
| State and receipts as old as your longest outage | The scanner traces each block against its parent's state, sweeps read balances at the confirmed block, payouts prove the treasury's nonce there | The scanner waits as `evm_node_state_unavailable` or `evm_node_history_unavailable` until a node serves those blocks. |
| `eth_getCode` at the GasPriceOracle predeploy | Tells an OP-stack network, whose fees carry an L1 part, from the others | The network is left out. |

**A full node or an archive.** A full node keeps the state of its last 128 blocks or so: about 25 minutes on Ethereum
and under a minute on BSC (about 125 blocks, 56 seconds, measured on BSC testnet's data-seed node). An archive node has
no such bound. Ethereum runs on a full node through an outage of about 12 minutes: at the 64-block depth, the block
sweeps read at is already about 13 minutes old. **BSC needs an archive node, or a plan that traces and reads state as
old as the longest outage you accept.**

**One trace method per network.** The two methods number an internal transfer differently, because `trace_block`
leaves out calls to precompiles, and the number is part of how Fiatless tells one payment from another. Each block
records the method it was read with, and a network keeps that method: when it stops answering, the scanner waits until
the node confirms the block before it and only then moves to the other method. Move a network to a node that answers
the other method only during a quiet period, with no deposit still confirming, and keep one node implementation per
network.

### Rate and latency {#rate-and-latency}

The network's requests per second (`ETHEREUM_RPS`, `BSC_RPS`, a console network's profile `rps`) are shared by its
scanner, payouts and sweeps on each replica. Behind the head the scanner spends about three requests a block, plus a
head read a second, so it catches up at about the rate divided by three, in blocks a second.

| Network | Block | Rate to catch up at three times the chain | State the node must keep |
|---|---|---|---|
| Ethereum | 12 s | 1 or more (the default 10 is ample) | Your longest outage; a full node keeps about 25 minutes |
| BSC | 0.45 s | 20 or more: at 25 the scanner read about 8 blocks a second on BSC testnet, at 10 about 3 | Your longest outage; an archive |
| An OP-stack network at 2 s, Polygon | 2 s | 5 or more | A full node keeps about 4 minutes |
| Base, Arbitrum | 0.2 to 0.25 s | 36 to 45 or more; give such a network a confirmation count of at least 64 | An archive |

Each live run has 8 seconds for its first block: on BSC, time the three calls on a recent block near the gas limit
from the host that runs Fiatless, and each must answer well under 0.7 seconds with a body of many kilobytes, not an
error. On a node that traces with `trace_block`, ask that method in the last call instead.

```sh
n=0x<block number in hex>; url=<BSC_NODE_URL>
for body in \
  '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["'$n'",true]}' \
  '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["'$n'"]}' \
  '{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["'$n'",{"tracer":"callTracer"}]}'
do
  curl -s -o /dev/null -w '%{time_total} s, %{size_download} bytes\n' \
    -H 'Content-Type: application/json' -d "$body" "$url"
done
```

A slower node falls behind the confirmation count, so the network's payouts wait. One that cannot read a block inside
the 8 seconds holds the scanner on it as `evm_node_slower_than_run`.

### What the scanner asks a day {#calls-a-day}

At the head, per network, before payouts, sweeps, Counts and the deposit reconciliation's balance reads:

| Network | Blocks a day | `eth_getBlockByNumber` | `eth_getBlockReceipts` | Trace calls | Head reads |
|---|---|---|---|---|---|
| Ethereum | 7,200 | 7,200 | 7,200 | about 7,200 | about 8,640 (every 10 s) |
| BSC | 192,000 | 192,000 | 192,000 | about 192,000 | about 28,800 (every 3 s) |

So Ethereum's scanner makes about 30,000 calls a day, about 1 million a month, and BSC's about 600,000 a day, about 18
million a month. Catching up after an outage reads the missed blocks on top.

## Providers {#providers}

| Option | What it answers | About a month | Checked by us |
|---|---|---|---|
| Your own node: an execution client with its trace API on (Geth `--http.api eth,net,web3,debug`; Erigon, reth or Nethermind with their `trace` module), beside a consensus client on Ethereum | Everything above; an archive has no state bound | The server. Geth asks for 4 cores, 16 GB of RAM, a 2 TB SSD and 25 Mbit/s for Ethereum; a BSC archive on BNB Chain's Erigon 16 cores, 128 GB of RAM and 10 TB of NVMe ([geth](https://geth.ethereum.org/docs/getting-started/hardware-requirements), [BNB Chain](https://docs.bnbchain.org/bnb-smart-chain/developers/node_operators/node_best_practices/)) | Testnets only |
| Chainstack, Growth plan or higher | Debug and trace methods and archive data from Growth; its free plan has neither | Growth is $49 for 20 million request units at 250 a second, then $15 a million; Pro is $199 for 80 million. A call is 1 unit, a trace or a block 127 or more behind the head 2. Ethereum's scanner uses about 1.1 million units a month, BSC's about 24 million: both on Growth come to about $125 with the extra units, or Pro at $199 (read 2026-12-04 from [its pricing](https://chainstack.com/pricing/) and [request units](https://docs.chainstack.com/docs/request-units)) | Not yet on mainnet |
| A free public endpoint | Few trace: of 32 BSC mainnet endpoints probed in October 2026, two traced, both limited to a few requests a minute | $0 | Never for mainnet |

On test networks, these answered what the scanner needs (2026-09-30): BSC testnet's
`data-seed-prebsc-1-s1.bnbchain.org:8545` and its siblings (receipts and `callTracer`, recent blocks only, about 10,000
requests per 5 minutes, so `BSC_RPS=25` is the most they carry), PublicNode's BSC testnet, Base Sepolia and OP Sepolia
endpoints (`trace_block`), and ethpandaops' Sepolia RPC (`callTracer` and old receipts).

Set one URL per network, its key inside, in a file (see [Set it up](nodes.md#set-it-up)):

```sh
ETHEREUM_NODE_URL_FILE=/run/secrets/fiatless_api/ethereum-node-url
ETHEREUM_RPS=10
BSC_NODE_URL_FILE=/run/secrets/fiatless_api/bsc-node-url
BSC_RPS=25
```

where each file holds one line such as `https://<your provider's endpoint for that network>/<your key>`.

## Waiting on the node {#waiting-on-the-node}

A node that cannot serve the scanner's next block holds the scanner on it: nothing is skipped, and the network's
payouts and sweeps wait with it. `/readyz` names the wait under `money_lanes`, `task_health.last_error` names the call,
and `chain_sync_checkpoints.last_error` holds the wait's name. Each resumes by itself once a node serves the block.

| Wait | What happened | What to do |
|---|---|---|
| `evm_node_state_unavailable` | The node answered the block's trace with pruned state (`missing trie node`, `historical state not available`, `is pruned`): the block is older than the state the node keeps. | Point the network at a node that holds that block's state, an archive, and recreate the api. Keep that node: the next long outage wedges a pruned one again. |
| `evm_node_history_unavailable` | The node answered a block with transactions with no receipts, or geth's `pruned history unavailable`. | The same, with a node that keeps that block's receipts. |
| `evm_node_no_trace_method` | The node answers neither trace method. | A plan with traces, or your own node. |
| `evm_node_trace_refused` | The node refused a trace without saying the method is missing: a bare 403 or 404, or `upstream service not available`. With `kept until the node confirms block <N>` the network's own method stopped answering, and the scanner moves to the other one once block N is confirmed. | If it lasts, ask both trace methods for the waiting block yourself, then move to a node that answers one. |
| `evm_node_trace_failed` | The node served the block and its receipts, but its trace timed out or failed. The trace is asked again after a pause that doubles from 1 to 15 minutes. | Trace another block with transactions on the same node to tell a slow node from a block no node traces. For a block no node traces, `fiatless evm-untraceable-pass` passes it once an archive proves what it moved; its usage lists the flags. |
| `evm_node_slower_than_run` | No block finished inside the live scanner's 8-second run. | A node that answers a full block, its receipts and its trace each well under 0.7 seconds. |
| `evm_node_response_too_large` | The node answered a block or its receipts with more than 256 MiB, more than any real block holds. | Another node: this one, or a proxy in front of it, is broken. |

Point a network at another node by its setting (`ETHEREUM_NODE_URL`, `BSC_NODE_URL`, or the variable a console
network's node profile names) and recreate the api with `up -d --force-recreate api`; a restart can keep the old value.
Never move the scanner forward by hand or start the network over: that skips the blocks in between, with the deposits
in them. When no node you can reach serves the missed blocks, `fiatless reanchor` moves the scanner to a finalized
block only after an archive on another host proves that nothing of this install moved in the gap; its usage lists
what it needs.

### What a node that keeps only recent state never answers {#pruned-node-limits}

Some reads look back further than a full node's window. On such a node they never land, and nothing else fails:

- **Whether the treasury was used before Fiatless.** After a treasury is bound, Fiatless reads its nonce and code at
  the block where it first saw the binding, and the network's page shows **Used before Fiatless** when it had sent a
  transaction or held code. Once that block is older than the node's state, the reading never lands: the
  `treasury-freshness` task keeps failing in `task_health`, and the page shows the mark neither way. Read the
  treasury's history in a block explorer, or point the network at an archive node for a while.
- **Whether a new customer address was fresh.** No indexer is asked: each customer address is read on the network's
  own node, its nonce and code at the block it was created at, soon after it is created. When the node dropped that
  block's state before the read, it never answers: the address stays pending, as `fiatless history` counts it, and
  is never swept automatically. A BSC full node keeps less than a minute of state.

On a test stack whose BSC node keeps a minute of state, these readings usually stay unread.

### What no node shows: permits {#permits}

A token permit (EIP-2612) is signed off chain and leaves nothing on chain until someone uses it. The checks that call
an address fresh, no transaction sent and no code, cannot see one. So an address is swept automatically only when it
was fresh at its creation, and that rule holds only for a seed nobody else ever held: anyone who once held the seed
could have signed a permit for any of its addresses. A permit used later moves the tokens without Fiatless: a customer
address then shows **Ledger counts more** ([DepositGapsOpen](../alerts/deposits.md#depositgapsopen)) and the treasury
**Spent outside Fiatless**. Generate every seed fresh and offline ([Custody](../security/custody.md)).

### One seed on several networks {#one-seed}

Every EVM network derives its customer addresses at `m/44'/60'/0'/0/<index>`, so networks given the same seed hand out
the same address at an index. Such networks keep one counter: an index, and so an address, goes to one customer
whichever of them asked, and a payment sent to that address on another of them credits nobody. It is not read there:
the coins stay at the address, whose key the seed holds, until you move them by hand and settle with the customer.
[`raise-deposit-index`](../reference/cli.md#raise-deposit-index) and
[`recovery-index-floor`](../reference/cli.md#recovery-index-floor) raise the counter of every network on the seed and
path at once. A network on a seed of its own keeps its own counter.

## A node on another chain {#chain-id-stop}

At every start each network asks its node `eth_chainId` and is left out when the answer is not its chain:
`the node at ETHEREUM_NODE_URL failed its chain id check ...; point ETHEREUM_NODE_URL at a reachable node of chain 1`.
The other networks start without it, and `/readyz` names it.

While a network runs, every transaction is checked against the chain id it was signed for. A transaction signed for
another chain, or one whose chain id or signature fields the provider dropped or garbled, stops the scanner on its
block: `task_health.last_error` says `transaction chain ID <X> differs from configured <id>`, or names the missing
field. The scanner retries the block every cycle and skips nothing: point the network at a node of the right chain
and recreate the api.

## Networks added from the console {#dynamic-networks}

On the console's **Networks** page, **Add**, then **Add EVM chain**, stages an EIP-155 network, on every deployment.
It needs the `custom:blockchains.configure` permission. Nothing goes live on Save:
the next restart brings it up, the same checks as Ethereum's included, and a staged network that does not resolve is
left out and named in `/readyz`. No network added this way has been run on mainnet yet. Before it takes real money,
read the chain's finality, set its confirmation count on its page (12 unless you change it; a chain that has reorged
deeper needs more), and send small test deposits and payouts.

The api reads two profile catalogs, each profile's `environment` equal to the install's `MODE`. They carry the names
of the variables that hold the seed and the node's URL, never the values:

```sh
EVM_DYNAMIC_SIGNER_PROFILES_JSON='[{"id":"base-signer","environment":"mainnet","mnemonic_env":"BASE_WALLET_MNEMONIC"}]'
EVM_DYNAMIC_NODE_PROFILES_JSON='[{"id":"base-node","environment":"mainnet","chain_id":8453,"provider":"your-provider","rpc_url_env":"BASE_NODE_URL","rps":45}]'
BASE_WALLET_MNEMONIC_FILE=/run/secrets/fiatless_api/base-mnemonic
BASE_NODE_URL_FILE=/run/secrets/fiatless_api/base-node-url
```

A signer profile's seed variable must end in `_MNEMONIC` and its passphrase variable in `_PASSPHRASE`, and a node
profile's URL variable in `_URL`, the names whose `_FILE` form is read: any other name leaves every console-added
network out. A private or `localhost` node URL is refused unless `EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS=true`. The node
must answer everything in [What the node must answer](#node-requirements), and its `rps` is sized as above for the
chain's block time: measure that on the node before you add the network, and again after each of the chain's
upgrades.

In the one image's settings file, write each catalog without the single quotes: Docker passes a quote there as part of
the value ([Configuration](../install/configuration.md#where-settings-live)).

### Add one {#add-a-network}

Before you start: the catalogs above are set on the api, with the profile's `chain_id` equal to the chain you add; the
node is up and answers with that chain id; the console reaches `https://chainid.network`, where its list of chains
comes from; the chain is not one built in (1, 56, 97 or 11155111), and its native coin has 18 decimals; and fewer than
{{ facts.dynamic_evm_max_networks }} networks are staged, since a start admits none past that.

1. On **Networks**, press **Add**, then **Add EVM chain**, and pick the chain by name or chain id.
2. Type the two profile ids exactly as the catalogs hold them.
3. Leave **Coin type** at 60 unless your custody decision says otherwise: every EVM address derives with 60, and the
   treasury derived at this coin type is bound at the network's first start.
4. Give its fee limits: the most gas one payout may sign, the most a gas unit may cost and the most one payout may
   spend, in the chain's own coin. There is no default; take them from the chain's own fees
   ([Payout fee policies](../run/money-lanes.md#payout-policies)).
5. **Save.** It asks the node for the chain id first, and writes nothing unless it answers with it within 15 seconds.
   `<chain> is staged as blockchain <uuid> (pending_restart)` means done, audited as
   `admin_console.blockchains.configure`. The other answers name what to fix: a profile id the catalog lacks for this
   mode (`dynamic EVM signer profile "<id>" is unavailable for <mode>`), a variable the profile names that is unset
   (`reference is unresolved`), a node that did not answer (`did not report chain ID <id> within 15s`), a chain staged
   before with other profiles (`conflicts with the existing chain`), or too many networks
   (`Dynamic EVM network limit reached`). Saving the same profiles again is harmless.

Then restart the api; recreate it if you changed a setting such as a catalog
([Applying a change](../install/configuration.md#apply-a-change)). The start binds the network's treasury from the
signer profile's seed, writes its identity, its first policy at its confirmation count and its native coin, and starts
its scanner. A staged network that fails any of these is left out alone, named in `/readyz`, and tried again at the
next start. Check it before it takes deposits: `/readyz` answers `ready`, the network's page shows its last block
moving, and its treasury matches what your own tools derive ([Treasuries](../install/launch-checklist.md#bind-treasuries)).
Payouts on it follow `EVM_OUTBOUND_ENABLED`, within its fee limits; sweeping follows its policies and its Auto sweep.

There is no undo in the console and no delete. To keep a staged network out of the next start, set
`chains.is_active = false` for code `evm-<chain id>`, as the schema owner; a start admits only active chains. What a
start already wrote, the treasury binding, the identity and its list of assets, stays.

## A block its node cannot trace {#untraceable-block}

`chain_sync_checkpoints.last_error` is `evm_node_trace_failed`: the node served the scanner's next block and its
receipts, then not its trace. Nothing is skipped: the network's deposits, payouts and sweeps wait. After a second
failed try in a row the scanner leaves the trace alone for a pause, 1 minute doubling up to 15, and
`task_health.last_error` says when it asks again; from the third, `/readyz` answers `degraded` until the block is read.

A call tracer copies each call's input, which costs no gas, so a transaction can make a trace no node finishes. To
tell a slow node from such a block:

1. Time the trace of the waiting block on the configured node and on another, allowing it minutes:

   ```sh
   curl -s -o /dev/null --max-time 300 -w '%{time_total} s, %{size_download} bytes\n' \
     -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["<block in hex>",{"tracer":"callTracer"}]}' \
     https://<node>
   ```

   A node that answers well under a second is one to point the network at. When every node fails, or answers hundreds
   of MB, a transaction of the block cannot be traced.
2. Find it: the block's transactions by gas used (`eth_getBlockReceipts`), then `debug_traceTransaction` with
   `callTracer` for the likeliest. The one that fails is it.
3. Pass it:

   ```sh
   fiatless-cli evm-untraceable-pass -network <uuid> -tx <hash> -archive https://<archive node> \
     -operator <you> -reason "<what you found>"
   ```

   It traces each other transaction of the block alone and refuses, naming it, unless each answers; then it proves
   that each named one fails. An archive node on another host replays the untraced ones, and the command names every
   address of yours whose balance they moved beyond their own value and fee: no scanner can credit such a payment.
   Give their sum back with `-uncredited <wei>`; the deposit reconciliation then raises a customer address's share as
   [DepositGapsOpen](../alerts/deposits.md#depositgapsopen), credited from the console, and the treasury's is counted.
   `-blocks <n>` passes a run of up to 16 such blocks at once. Keep a provider key out of the command line: leave
   `-archive` out and set `FIATLESS_ARCHIVE_URL_FILE` to a file holding the URL instead.

On success the scanner reads the block from the pass at its next cycle, credits what every other transaction moved,
and goes on. The command is audited as `chain_sync_checkpoint.pass_untraceable`.

## A gap no node serves {#reanchor}

When no node you can reach serves the blocks a scanner waits on (`evm_node_state_unavailable`,
`evm_node_history_unavailable` or `evm_node_response_too_large`), `fiatless-cli reanchor` moves it to a finalized
block and skips the gap, only once an archive node on another host proves that nothing of this install moved in it:
the same hashes at both ends, the same balances and nonces of every address you track, and no transfer of a listed
token from or to one of them.

```sh
fiatless-cli reanchor -network <uuid> -anchor <finalized block> -log-span <the provider's eth_getLogs range> \
  -operator <you> -reason "<what wedged it, and why the gap may be skipped>"
```

with the archive's URL in `FIATLESS_ARCHIVE_URL_FILE`. A refusal names what moved, and writes nothing. Do not use it
while a node that serves the gap is within reach, on a halted network, or for a scanner that is only behind: if
anything moved in the gap, the scanner must read it.

## OP-stack networks {#op-stack}

At every start each network asks its node for the code at the GasPriceOracle predeploy,
`0x420000000000000000000000000000000000000F`. Code there makes it an OP-stack network (Base, Optimism and the rest);
a node that does not answer leaves the network out. On an OP-stack network the sender also pays the receipt's
`l1Fee`, and since Isthmus an operator fee, so receipts are read whole and the recorded fee is their sum; what a
payout holds for them is under [Payout fee policies](../run/money-lanes.md#payout-policies). A receipt that cannot be
read right stops the scanner at its block, named in the log:

- `OP-stack receipt reports no l1Fee`: the provider strips the field. Point the network at an op-geth node or a
  provider that passes it through.
- `receipt reports only half of the operator fee parameters`: the provider mangles receipts. Use another node.
- `receipt charges an operator fee scalar, which is not modelled`: the chain turned on a fee this release cannot
  record. Keep the network out.

## When the database is the slow part {#database-waits}

A scanner or a confirmation whose write outlasts its run waits for the database, not the node:

- **`block <N> was read, but its write did not finish inside the scanner's 15s lease`.** The block was read; its write,
  one transaction, gets a lease sized by the block's transactions, events and effects, and one cut rolls back whole
  and is written again under twice the lease, up to 30 minutes. Nothing is skipped or half-written.
- **`confirmation write outlasted its lease`.** One transaction's confirmation is one database transaction. A cut one
  rolls back whole, the transactions behind it confirm first, and it is written again under a doubled lease, up to 3
  minutes; one cut on every run pages [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle).
- **`out of shared memory` (SQLSTATE 53200).** PostgreSQL's lock table is full, and every session that needs a lock
  fails, on every network; each lane retries at its next run. Fiatless keeps its share small, so find who holds the
  locks with the first query below. If it is the install's own lanes, raise `max_locks_per_transaction` (256 holds four
  times the default 64) and restart the database server; a standby needs the same or a higher value
  ([A lane failing with out of shared memory](../troubleshooting.md#out-of-shared-memory)).

Find what holds the database:

```sql
SELECT lock.pid, count(*) AS locks, session.usename, session.state,
       now() - session.xact_start AS open_for, left(session.query, 80) AS query
  FROM pg_locks AS lock
  JOIN pg_stat_activity AS session ON session.pid = lock.pid
 GROUP BY lock.pid, session.usename, session.state, session.xact_start, session.query
 ORDER BY locks DESC
 LIMIT 10;

SELECT pid, state, wait_event_type, wait_event, now() - xact_start AS open_for, left(query, 120) AS query
  FROM pg_stat_activity
 WHERE datname = current_database() AND xact_start < now() - interval '10 seconds'
 ORDER BY xact_start;
```

End a session that should not be there with `SELECT pg_cancel_backend(<pid>)`, then `pg_terminate_backend(<pid>)` if
it stays. Otherwise the database is short of CPU or I/O, or too far away: relieve it, and the lanes resume by
themselves. Statistics older than a large payment can plan its confirmation badly: autovacuum takes new ones within
minutes, and `ANALYZE;` as the schema owner lets the next run fit. Never move a scanner forward by hand or start the
network over to get past a slow write: that skips the block and every deposit in it.
