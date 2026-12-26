---
title: "Halted scanner"
---

# Halted scanner

A scanner halts when it sees something it must not guess about. It stays halted until a person finds the cause and
clears it. [ScannerHalted](../alerts/scanners.md#scannerhalted) fires meanwhile.

While a network is halted, it credits no deposit, issues no new customer address (`409`, `network_halted`), and sends no
payout or sweep. Other networks run as before. A payout that a reorg took off the chain does not halt anything: see
[PayoutOffChain](../alerts/payouts.md#payoutoffchain).

## 1. Find the halt {#find-the-halt}

```sql
SELECT id, blockchain_id, stream, halted_at, halt_reason, last_error,
       next_position, observed_position, lease_owner, lease_expires_at
  FROM chain_sync_checkpoints
 WHERE halted_at IS NOT NULL
 ORDER BY halted_at;
```

Write down `halt_reason` and `last_error`: clearing the halt removes them.

## 2. Find the cause {#diagnose}

A halt cleared without its cause fixed comes back, or lets a wrong block in. If you do not know the cause yet, leave the
network halted.

| `halt_reason` | What to do before you clear it |
|---|---|
| `node_head_below_checkpoint` | The node holds another chain, or is syncing from scratch. Use a node of this network, or wait until its head passes `next_position`. If a test network was reset, do not clear: [start it over](../connect/nodes.md#node-reset) |
| `invalid_node_heads`, `node_head_overflow`, `node_block_position_mismatch`, `skip_without_anchor` | The node answers wrongly. Use another node |
| `reorg_depth_exceeded` | The chain replaced more blocks than the scanner follows: [A reorg deeper than the depth](#reorg-past-depth) |
| `canonical_content_conflict` | Two answers for one block differ. The api's `task failed` line at `halted_at` names both. Compare them with a public explorer, and use another node if yours is wrong. If the stored one is wrong, report it |
| `reorg_projection_failed` | The scanner could not take back what a replaced block had posted. Report it with the api's log: clearing alone fails the same way |
| Any other | Use another node of this network. If it halts again, leave it halted and report it with the api's log |

After you change a node, [recreate the `api`](../install/configuration.md#apply-a-change).

## 3. Clear the halt {#clear-the-halt}

On the network's page in the console press **Clear halt**, and give what you found as the reason. It takes
`custom:scanners.clear_halt`, which only `security_admin` holds at first. If it says that a scanner still holds the
lease, try again after `lease_expires_at`. No command clears a halt.

## 4. Verify recovery {#verify}

```sql
SELECT halted_at, scanner_stale, scanner_lag, last_successful_scan_at,
       next_position, observed_position
  FROM chain_sync_checkpoints WHERE id = '<id>';
```

`last_successful_scan_at` must move within a minute, with `halted_at` empty. Payouts go on once the scanner has caught
up. If it halts again, go back to step 2. The audit log keeps who cleared it and why:

```sql
SELECT actor_id, occurred_at, before_state, metadata
  FROM audit_events
 WHERE target_type = 'chain_sync_checkpoint' AND target_id = '<id>'
 ORDER BY occurred_at DESC;
```

## A Tron contract the scanner cannot read

The scanner fails on one block at every cycle, and [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle)
fires. The network's `last_error` is `tron_contract_unreadable`, and `task_health.last_error` names the block and the
transaction:

```
tron_contract_unreadable: Tron block 72441760 0000000004515fa0…: decode Tron transfer contract 9c78f385…: protobuf-java refuses this encoding: …
```

This release cannot read that transaction. Deposits, payouts and sweeps on Tron wait behind it. Report it. To go on
before a new release, prove that it moves none of your money, and have the scanner skip it alone:

1. Run the check ([Run a command](../install/deploy.md#commands)) against a java-tron node's HTTP API:

   ```sh
   fiatless-cli tron-unreadable-check -tx <transaction id> -block <block hash> \
     -node <node HTTP API>
   ```

   It looks for your addresses in everything the node says about the transaction. Do not compare by eye: the node shows
   a TRC-20 recipient only in hex. If the URL holds a key, leave `-node` out and give the URL in a file that
   `FIATLESS_TRON_TRACE_NODE_URL_FILE` names.

   The node must answer `getblockbalance` for the block. On Nile, `https://nile.trongrid.io` does. On mainnet, TronGrid
   does not: use your own node that had `storage.balance.history.lookup` set to `true` when it processed the block. A
   node started from a snapshot from before the block, with that setting on, can sync past it.
2. **If it refuses, do not skip the transaction.** When it names one of your addresses, the transaction moves your
   money: wait for a release that reads it. When the node lacks an answer, use another node.
3. When it finds none of your addresses, save its output and the node's answers with the incident. Paste the node's URL
   at `read` (curl 8.3 or later):

   ```sh
   read -rs NODE_URL && export NODE_URL
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/gettransactionbyid' -d '{"value":"<transaction id>","visible":true}'
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/gettransactioninfobyid' -d '{"value":"<transaction id>","visible":true}'
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/getblockbalance' -d '{"hash":"<block hash>","number":<block number>,"visible":true}'
   unset NODE_URL
   ```

4. Set `TRON_CANONICAL_PASS_UNREADABLE=<transaction id>@<block hash>` (several are split by commas) and
   [recreate the `api`](../install/configuration.md#apply-a-change). The scanner goes on within a minute.

Remove the entry once a release reads the transaction.

## A Solana transaction the scanner cannot read

The same, on Solana: the network's `last_error` is `solana_transaction_unreadable`, and `task_health.last_error` names
the slot, the block and the transaction:

```
solana_transaction_unreadable: Solana slot 467234496 block 79paNCbA3zdv… transaction 4 2mNn4cvz…: account key 9 "…": …
```

1. **Use another provider's node first.** Change `SOLANA_NODE_URL` and
   [recreate the `api`](../install/configuration.md#apply-a-change). A node or a proxy that spoils its answers is the
   likely cause, and the scanner then goes on by itself.
2. If every node gives the same, report it, and check that the transaction moves none of your money. Run it in the api's
   container ([Run a command](../install/deploy.md#commands)). The network's id ends the address of its page in the
   console:

   ```sh
   fiatless solana-unreadable-check -network <network_id> -tx <signature> -block <block hash>
   ```

3. **If it refuses, do not skip the transaction.** When it names one of your addresses, wait for a release that reads
   it.
4. When it finds none of your addresses, save its output and the node's answers with the incident. Paste
   `SOLANA_NODE_URL` at `read` (curl 8.3 or later):

   ```sh
   read -rs NODE_URL && export NODE_URL
   curl -s --variable %NODE_URL --expand-url '{{NODE_URL}}' -X POST -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"getTransaction","params":["<signature>",{"encoding":"jsonParsed","commitment":"finalized","maxSupportedTransactionVersion":1}]}'
   curl -s --variable %NODE_URL --expand-url '{{NODE_URL}}' -X POST -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[<slot>,{"commitment":"finalized","transactionDetails":"signatures","maxSupportedTransactionVersion":1,"rewards":false}]}'
   unset NODE_URL
   ```

5. Set `SOLANA_CANONICAL_PASS_UNREADABLE=<signature>@<block hash>` (several are split by commas) and
   [recreate the `api`](../install/configuration.md#apply-a-change).

Remove the entry once a release reads the transaction.

## Rare cases {#clear-rare-cases}

### A reorg deeper than the depth {#reorg-past-depth}

After a clear alone the scanner halts again, until its depth reaches past the replaced blocks. Count them: compare these
with a public explorer, newest first, until a hash agrees.

```sql
SELECT position, block_hash FROM chain_blocks
 WHERE blockchain_id = '<network id>' AND status = 'canonical'
 ORDER BY position DESC LIMIT 200;
```

1. Raise the network's confirmation count above that number
   ([Changing a depth](../run/confirmation-depths.md#rotate-a-policy)). Do this first: Bitcoin does not start while the
   depth reaches the count.
2. Set `BITCOIN_CANONICAL_MAX_REORG_DEPTH` or `EVM_MAX_REORG_DEPTH` to at least that number and below the count, and
   [recreate the `api`](../install/configuration.md#apply-a-change).
3. Clear the halt. The scanner takes the replaced blocks back and reads the new ones. A payment that is in them confirms
   again; one that is not is taken back.

For the payouts the reorg took, see [PayoutOffChain](../alerts/payouts.md#payoutoffchain) and
[FailedPayoutLanded](../alerts/payouts.md#failedpayoutlanded).

If someone pressed **Count** at a block the reorg replaced, the gateway books what is new in the blocks that replaced it.
A payment that Count took in and the new blocks do not hold stays in the ledger. If it lands again above the Count's
block, it is booked a second time. The ledger then counts more than the treasury holds, and the network's page in the
console shows **Ledger counts more** with the amount. No button corrects it: escalate it to whoever owns the deployment's
funds.

On Tron, Solana and XRPL the depth cannot be raised. Use another node and clear. If that node agrees with the new blocks
too, leave the halt and report it.

### The finalized block stays empty {#finalized-after-a-node-reset}

After `node_head_below_checkpoint` on an OP-stack network or Arbitrum, `chain_sync_checkpoints.finalized_position` can
stay empty, and the treasury and deposit balance checks wait for it. Before you clear, raise `EVM_MAX_REORG_DEPTH` until
the [kept blocks](../connect/database.md#blocks-it-keeps) reach back past finality, and recreate the `api`. Set it back
once the position is filled.
