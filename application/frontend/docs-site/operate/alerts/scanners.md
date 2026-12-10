---
title: "Scanners"
---

# Scanners

Each network's scanner: behind its chain, or halted.

## ScannerBehindHead {#scannerbehindhead}

A network's scanner is behind its chain: its last block is over 15 minutes behind the node's head, it completed no step
for 15 minutes, or it sits at a head that stopped. Deposits on that network are credited late. Once it is as many blocks
behind as the network's confirmation count (one block, on a network that confirms by the finalized tag), payouts and sweeps
wait too. They go on by themselves when it catches up.

```sql
SELECT blockchain_id, stream, next_position, observed_position - (next_position - 1) AS lag_blocks,
       clock_timestamp() - last_successful_scan_at AS since_success, halted_at, last_error
  FROM chain_sync_checkpoints ORDER BY last_successful_scan_at;
SELECT task_name, state, consecutive_failures,
       clock_timestamp() - updated_at AS since_heartbeat, left(last_error, 200) AS last_error
  FROM task_health WHERE task_name LIKE 'canonical-%-live-%';
```

1. `halted_at` is set: this is [ScannerHalted](#scannerhalted).
2. `last_error` names a node that cannot serve the next block: see [the codes](#node-codes).
3. No error, and `lag_blocks` falls: it works off a backlog after an outage. Wait. On a free Tron plan this takes hours
   to days ([Catching up on a free plan](../connect/tron.md#catching-up-on-a-free-plan)).
4. No error, and `lag_blocks` grows: the node's request budget is too small for the chain. Raise the network's `*_RPS`
   within your plan, or take a larger plan or a faster node ([Nodes](../connect/nodes.md)), and
   [recreate the `api`](../install/configuration.md#apply-a-change).

Never move `next_position` by hand: the blocks it skips carry deposits.

### ScannerStreamStalled {#scannerstreamstalled}

The last successful step is over 15 minutes old: no deposit is detected on that network. The lane's
`task_health.last_error` says how each step ends. A step cut by its deadline is a node that takes calls and never answers: fix or replace it.

No row, or an old heartbeat: no replica runs the network. `/readyz`, read with an `admin:metrics` key, says why under
`chains`. A network you retired keeps aging: silence the alert for its `network_id`.

### ScannerHeadFrozen {#scannerheadfrozen}

The scanner is at its node's head, and that block is over an hour old (three hours on Bitcoin). Compare
`observed_position` in `chain_sync_checkpoints` with a public explorer.

- The explorer is ahead: the node stopped following its chain. Its disk is full, it lost its peers, or it needs an
  upgrade. Fix it or change to another node ([Node outages](../incidents/node-outages.md)).
- The explorer shows the same head: the chain stopped, or it is a quiet test network. Silence the alert for its
  `network_id`.

### The node cannot serve the next block {#node-codes}

The scanner waits on that block, asks again every cycle and never skips it. Behind a pooled URL the next answer often
comes from a healthy node, so act only if the code stays.

| `last_error` | What to do |
|---|---|
| `evm_node_state_unavailable`, `evm_node_history_unavailable` | The node dropped the block's state or receipts: [Waiting on the node](../connect/evm-nodes.md#waiting-on-the-node). If no node has them: [A gap no node serves](../connect/evm-nodes.md#reanchor) |
| `evm_node_trace_failed` | [A block its node cannot trace](../connect/evm-nodes.md#untraceable-block) |
| `tron_contract_unreadable`, `solana_transaction_unreadable` | One transaction cannot be read, and a person decides whether to skip it: [on Tron](../incidents/halted-scanner.md#a-tron-contract-the-scanner-cannot-read), [on Solana](../incidents/halted-scanner.md#a-solana-transaction-the-scanner-cannot-read) |
| `evm_node_slower_than_run`, `solana_node_slower_than_lease`, `tron_node_slower_than_lease` | The node is too slow for the block. Use a faster one, on the `api`'s own network if you can. On a small Tron plan: [Small plans](../connect/tron.md#small-plans) |
| `solana_node_history_unavailable` | Use a node whose `getFirstAvailableBlock` is at or below `next_position` |
| `evm_node_response_too_large`, `bitcoin_node_response_too_large`, `solana_node_response_too_large`, `tron_node_response_too_large`, `xrpl_node_response_too_large`, `solana_node_answer_malformed`, `solana_node_height_discontinuous`, `decode_failed` on XRPL | The answer holds something no valid block does: the node, or a proxy before it, is broken. Use another node. If a healthy node answers the same, report it |

## ScannerHalted {#scannerhalted}

The scanner stopped itself on something it must not guess about: a reorg deeper than the network's confirmations, a node
whose head is far below the block it stopped at, or two different answers for one block. It never clears by itself.
Nothing on that network is credited, it issues no new customer address, and its payouts and sweeps wait. Every other
network runs.

Follow [Halted scanner](../incidents/halted-scanner.md): record the reason, find the cause, and only then clear the halt
on the network's page.

## Rare cases {#rare-cases}

**Payouts wait although the scanner is close.** On Solana a payout goes out only while the scanner is at its node's head
and its last step is under 15 seconds old, so a slow node holds payouts without falling behind. Use a node close to the
`api`.

**Blocks you deleted by hand.** Each network remembers where its last clean-up of old blocks stopped. If you delete a
network's blocks yourself, delete that row too, and the next clean-up starts from the oldest block:

```sql
DELETE FROM chain_blocks_retention_cursors WHERE blockchain_id = '<network id>';
```
