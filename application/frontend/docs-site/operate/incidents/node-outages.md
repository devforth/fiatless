---
title: "Node outages"
---

# Node outages

Each network reads its chain through one node. While that node is down, only its own network waits.

## What stops {#what-stops}

The scanner waits at the block it stopped on and skips nothing, so deposits are credited late. Payouts and sweeps wait
too, once the scanner is as many blocks behind as the network's confirmations. Everything goes on by itself when the
node answers again. [ScannerBehindHead](../alerts/scanners.md#scannerbehindhead) fires after 15 minutes and says what
each wait means.

## Catching up {#catch-up}

The scanner reads every missed block and credits the deposits in them. To make it faster, raise the network's `*_RPS`
within your provider's limit and [recreate the `api`](../install/configuration.md#apply-a-change).

## Changing the node {#switching-provider}

Choose a second provider before you need one. To change, set the network's node setting, such as `ETHEREUM_NODE_URL`,
and create the api's container again:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

The scanner goes on from its last block. A node of another network is refused at start, and `/readyz` names it.

## A gap longer than the node keeps {#gap-past-retention}

After a long outage the node may no longer have the next block. The scanner waits for it. Use a node that still has it:
an archive node on EVM, a node with a long ledger history on Solana and XRPL, an unpruned one on Bitcoin.

On EVM, when no node serves the gap, [`reanchor`](../connect/evm-nodes.md#reanchor) can skip it, after an archive node
proves that none of your money moved in it.

**Never move `next_position` by hand, and never start a network over to pass a gap:** the deposits in the skipped blocks
would be credited to nobody.

## A full disk {#full-disk}

- **The database's disk.** Every lane fails, on every network. Grow the volume: the lanes go on by themselves. After a
  long stop an EVM network may need [an archive node](#gap-past-retention).
- **The node's disk.** The node stops following its chain, and
  [ScannerBehindHead](../alerts/scanners.md#scannerbehindhead) fires.

## The node answers elsewhere but not here {#network-path}

The path between them broke, such as a VPN, a route or a DNS answer:
[Every node call times out](../alerts/lanes.md#node-calls-time-out).
