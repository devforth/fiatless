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
fires. The network's `last_error` is `tron_contract_unreadable`, and its page in the console says **Cannot read a
transaction in block N**. Deposits, payouts and sweeps on Tron wait behind it. Nothing skips it by itself.

1. **Use another node first**, and [recreate the `api`](../install/configuration.md#apply-a-change). If a node spoiled its
   answers, the scanner goes on.
2. If the line stays, open its transaction in an explorer. See whom it pays, and copy its id.
3. If the money did not leave any of your addresses, press **Skip…**, tick that you looked, and give what you saw as the
   reason. It takes `custom:scanners.skip_unreadable`, which only `security_admin` holds at first. The scanner leaves out
   that one transaction, only in that block, and goes on within a minute.
4. If it paid one of your customers, look at [Deposit gaps](../alerts/deposits.md#depositgapsopen) the next day, and
   paste the id when you credit the gap. On a [small Tron plan](../connect/tron.md#small-plans) the gap can come later.
   If it paid the treasury, **Count** the difference on Home.
5. Report the transaction, so that a release can read it.

Bitcoin and XRPL have no such button: report a transaction that stops one of them.

## A Solana transaction the scanner cannot read

The same, on Solana, with the same button. The network's `last_error` is `solana_transaction_unreadable`. A provider that
spoils its answers is the likely cause, so change `SOLANA_NODE_URL` first. If the page shows no such line, the node hid
the transaction's id, and only another node helps.

## Rare cases {#clear-rare-cases}

### A transaction you cannot skip {#skip-refused}

One of your own addresses signed it: a payout, a sweep, or a payment that someone made by hand from your treasury.
Skipped, it could be sent a second time. Use another node, or wait for a release that reads it. If the scanner has not
passed the block yet, it stops again on one you have skipped, once an answer shows your signature.

### A payment of yours that the page does not know {#skip-unsure}

The page knows a transaction as yours by your signature or by the gateway's own records. It cannot know one signed with a
second key of the treasury's account, or sent by someone you allowed to spend its tokens, with a TRC-20 approval or as a
Solana delegate. When the node does not show for sure who sent a transaction, the page says so. If the explorer shows
that the money left one of your addresses, do not skip it: a payout could be sent twice.

### What nobody tells you after a skip {#skip-not-checked}

The balance check does not read an address used before Fiatless, a closed address or a coin you have not enabled. Before
you skip, look in the explorer for payments to those.

### A skip, then a restore {#skip-and-restore}

A backup from before the skip does not hold it. The scanner stops on the same transaction, and you skip it again, also
while the recovery is open.

### A gap credited without the id {#skip-credit-without-id}

If the scanner reads the transaction after all, it takes back the credit that names it. A credit that named none stays,
and [LedgerAboveChain](../alerts/deposits.md#ledgerabovechain) fires: **Take back credit** settles it.

### A reorg deeper than the depth {#reorg-past-depth}

After a clear alone the scanner halts again, until its depth reaches past the replaced blocks. Count them: compare these
with a public explorer, newest first, until a hash agrees.

```sql
SELECT position, block_hash FROM chain_blocks
 WHERE blockchain_id = '<network id>' AND status = 'canonical'
 ORDER BY position DESC LIMIT 2000;
```

**On EVM, first switch Hold sends on and ask your merchants not to repeat any payout on that network.** One that the
reorg took can still arrive, and the customer would be paid twice.

1. **On Bitcoin only,** raise the network's confirmation count above that number
   ([Changing a depth](../run/confirmation-depths.md#rotate-a-policy)). Do this first: Bitcoin does not start while the
   depth reaches the count.
2. Set the depth to at least that number, and [recreate the `api`](../install/configuration.md#apply-a-change):
   - Bitcoin: `BITCOIN_CANONICAL_MAX_REORG_DEPTH`, below the count.
   - EVM: `EVM_MAX_REORG_DEPTH`. Set the network's requests per second, for example `ETHEREUM_RPS`, to at least a
     quarter of that number too, until the scanner has caught up. It must go back over all those blocks within 8
     seconds, one request after another, or it starts again from the beginning. So the node must answer fast: in 40 ms
     or less for 130 blocks, 20 ms for 250, 10 ms for 600 and 6 ms for 1000.
3. Clear the halt. The scanner takes the replaced blocks back and reads the new ones. A payment that is in them confirms
   again; one that is not is taken back.

For the payouts the reorg took, see [PayoutOffChain](../alerts/payouts.md#payoutoffchain) and
[FailedPayoutLanded](../alerts/payouts.md#failedpayoutlanded). On EVM, [check the
payouts](../connect/evm-nodes.md#ethereum-payouts-after-wrong-blocks), then switch **Hold sends** off and tell your
merchants which payouts they may repeat.

If someone pressed **Count** at a block the reorg replaced, the gateway books what is new in the blocks that replaced it.
A payment that Count took in and the new blocks do not hold stays in the ledger. If it lands again above the Count's
block, it is booked a second time. So is a payment you skipped and then counted, once the scanner reads it in a new
block. The ledger then counts more than the treasury holds, and the network's page in the console shows **Ledger counts
more** with the amount. No button corrects it: escalate it to whoever owns the deployment's funds.

On Tron, Solana and XRPL the depth cannot be raised. Use another node and clear. If that node agrees with the new blocks
too, leave the halt and report it.

### The finalized block stays empty {#finalized-after-a-node-reset}

After `node_head_below_checkpoint` on an OP-stack network or Arbitrum, `chain_sync_checkpoints.finalized_position` can
stay empty, and the treasury and deposit balance checks wait for it. Before you clear, raise `EVM_MAX_REORG_DEPTH` until
the [kept blocks](../connect/database.md#blocks-it-keeps) reach back past finality, and recreate the `api`. Set it back
once the position is filled.
