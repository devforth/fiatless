---
title: "Node outages"
---

# Node outages

What a node outage does to each network, and how Fiatless catches up. Each network reads its chain through one node,
the one its setting names, so its outage is that network's alone.

## What stops {#what-stops}

While a network's node does not answer, or cannot serve the next block:

- its scanner waits on the block it stopped at and skips nothing, so deposits on that network are credited late,
  once the blocks are read;
- its payouts and sweeps go on while the scanner is fewer blocks behind than the network's confirmations, then wait,
  spending no attempt, and resume by themselves once it is back inside them;
- every other network runs as before.

`/readyz` names the wait under `money_lanes` (to a key that holds `admin:metrics`, as everything this page says it
names), the lane's `task_health.last_error` names the call, and the
checkpoint's `last_error` names the wait. [ScannerStreamStalled](../alerts/scanners.md#scannerstreamstalled) pages when
a scanner has completed no step for 15 minutes, [ScannerBehindHead](../alerts/scanners.md#scannerbehindhead) says what
each wait means, and [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle) pages for the lane.

## Catching up {#catch-up}

Once the node answers again, each scanner resumes at the block it stopped on and reads every block made since, so the
deposits in them are credited, and announced to merchants, in order. How long that takes is the blocks made
meanwhile divided by the rate the scanner reaches within its node's request budget (`*_RPS`, and on EVM
`*_SCANNER_PREFETCH_DEPTH`): raise the budget within the provider's limit for the catch-up and recreate the api. The
lag falls while it drains; nothing needs doing.

## A gap longer than the node keeps {#gap-past-retention}

A node keeps old blocks, their receipts and the state the scanner reads only for so long, and an outage can outlast
it. The scanner then waits on the first block the node no longer serves, and never skips it:

- **EVM** waits as `evm_node_state_unavailable` or `evm_node_history_unavailable`. Point the network at a node that
  keeps that block, an archive, and recreate the api ([Waiting on the node](../connect/evm-nodes.md#waiting-on-the-node)).
  When no node you can reach serves the gap, [`reanchor`](../reference/cli.md#reanchor) moves the scanner past it, and
  only after an archive on another host proves that nothing of this install moved in the skipped blocks; nothing in
  them is credited.
- **Solana** waits as `solana_node_history_unavailable`. Point `SOLANA_NODE_URL` at a node whose
  `getFirstAvailableBlock` is at or below the waiting slot: an RPC with long-term storage, or your own node with a
  ledger that reaches back that far.
- **Bitcoin, Tron and XRPL** wait for a node that serves the block: a Bitcoin Core not pruned past it, a java-tron
  that holds it, a rippled whose history reaches that ledger. Nothing skips their blocks: point the network at such a
  node.

Never move a checkpoint's `next_position` by hand, and never start a network over to get past a gap: the skipped
blocks carry deposits that nothing would credit.

## Switching provider {#switching-provider}

Set the network's node setting (`ETHEREUM_NODE_URL`, `BSC_NODE_URL`, `TRON_NODE_ADDRESS`, `BITCOIN_NODE_URL`,
`SOLANA_NODE_URL`, `XRPL_NODE_URL`, or the variable a console network's node profile names) and recreate the api:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

A `restart` keeps the old environment. At start each network asks its node which network it serves and is left out,
named in `/readyz`, when the answer is another one ([What start checks](../connect/nodes.md#start-checks)). The
scanner goes on from its checkpoint on the new node. Fiatless reads one node per network, so keep a second provider
chosen in advance for this switch ([Your own node or a provider](../connect/nodes.md#own-node-or-provider)).

## The node answers elsewhere but not here {#network-path}

Several lanes failing together on timeouts while the same URL answers from the host is the path between them: a VPN
or route change on the host, a NAT or a provider's load balancer that dropped its state, a DNS resolver that answers
for a node's name with an address that goes nowhere. The api opens fresh connections by itself within about 25
seconds; what to check when it does not is under [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle).
Point the host at resolvers you control ([Your own resolvers](../connect/nodes.md#resolvers)).

## A full disk {#full-disk}

- **The database's disk.** PostgreSQL refuses writes once its disk is full: every lane that writes fails, on every
  network at once, [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle) pages and `/readyz` turns
  `degraded`. Grow the volume or free space; each lane retries by itself, unless the disk stayed full for longer than
  [the node keeps its blocks](#full-disk-past-retention). Each network keeps its blocks only for a window
  ([What it keeps of each chain](../connect/database.md#blocks-it-keeps)); watch the disk before it fills.
- **The node's disk.** A node that runs out of disk stops following its chain. The scanner stalls
  ([ScannerStreamStalled](../alerts/scanners.md#scannerstreamstalled)) or, on a node that keeps serving its last head,
  sees nothing wrong: when payouts stop landing ([PayoutNotOnChain](../alerts/payouts.md#payoutnotonchain)), compare
  the checkpoint's `observed_position` with a public explorer.

### Rare cases {#full-disk-rare-cases}

#### The database's disk stayed full for longer than the node keeps its blocks {#full-disk-past-retention}

A scanner that cannot write stays on its block, and an EVM node keeps a block's receipts and state only for a while.
Once the disk has room, that network does not catch up by itself: its scanner waits as
`evm_node_history_unavailable` or `evm_node_state_unavailable`, and its payouts and sweeps wait with it. The way out is
that of [a gap longer than the node keeps](#gap-past-retention), which names the other chains' waits too.
