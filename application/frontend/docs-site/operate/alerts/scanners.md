---
title: "Scanners"
---

# Scanners

Each network's scanner: stalled, behind its node, halted, or holding blocks past its window.

## ScannerStreamStalled {#scannerstreamstalled}

A scanner stream has not completed a step against its node in 15 minutes. No
deposits are being detected on that network, and no count-based metric can see
it — they all simply stop moving.

`fiatless_chain_sync_checkpoint_age_seconds` runs from the stream's
`last_successful_scan_at`. Every successful step sets it, a step at the node's
head with no new block included, so a chain with no new blocks (Bitcoin
between blocks, an idle testnet) stays under one poll interval. A claim or a
failed step does not set it, so replicas taking the lease in turn cannot keep
a stalled stream looking fresh; `updated_at` moves with every claim and failure
and says nothing here.

```sql
SELECT blockchain_id, stream, next_position, halted_at, halt_reason,
       clock_timestamp() - last_successful_scan_at AS since_success, last_error
  FROM chain_sync_checkpoints ORDER BY last_successful_scan_at;
SELECT task_name, state, consecutive_failures,
       clock_timestamp() - updated_at AS since_heartbeat, left(last_error, 200) AS last_error
  FROM task_health WHERE task_name LIKE 'canonical-%-live-%';
```

1. If `halted_at` is set, this is [ScannerHalted](#scannerhalted) — follow
   [Halted scanner](../incidents/halted-scanner.md) instead.
2. If the network's live lane, `canonical-<family>-live-<blockchain_id>`, is
   failing, its `task_health.last_error` says how each step ends: a node or
   provider fault, or a step cut by its own deadline, which is a node that
   takes calls and never answers. The checkpoint's own `last_error` is not
   written for a cut step, except an EVM run cut before its first block:
   `evm_node_slower_than_run` is a node too slow to read the next block inside
   the run. A checkpoint `last_error` of `evm_node_state_unavailable`,
   `evm_node_history_unavailable`, `evm_node_slower_than_run`,
   `evm_node_trace_failed`, `evm_node_response_too_large`,
   `bitcoin_node_response_too_large`, `bitcoin_node_block_unproven`, `solana_node_history_unavailable`,
   `solana_node_response_too_large`, `solana_node_answer_malformed`,
   `solana_node_slower_than_lease`, `solana_node_height_discontinuous`,
   `tron_node_response_too_large` or
   `xrpl_node_response_too_large` is a node that cannot serve the next block
   ([ScannerBehindHead](#scannerbehindhead)). Fix or replace the node; the stream resumes at the
   block it stopped on. On Bitcoin, Solana, Tron and XRPL a block's read may
   outlast the run, up to the scanner's lease less 5 s, so a block as large as
   the protocol allows is read; a step cut there is a node too slow for it.
   [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle) pages for the same lane.
3. If the lane's heartbeat is old or its row is missing, no replica runs it:
   check `/readyz` (its `chains` check names a network left out at startup, or
   one nothing runs) and [LaneHeartbeatMissing](lanes.md#laneheartbeatmissing). A retired network's
   checkpoint keeps aging, so silence this alert for its `network_id`.

A node that serves a frozen head is the one stall this alert cannot see: each
step at that head succeeds. See the end of [ScannerBehindHead](#scannerbehindhead).

Do not "fix" a stalled stream by moving `next_position` by hand. Skipping
positions loses deposits permanently; the reorg walk follows blocks, not
positions, for the same reason.

## ScannerBehindHead {#scannerbehindhead}

A scanner stream is behind the node's head. Freshness is not lag: a stream can
advance every cycle, so [ScannerStreamStalled](#scannerstreamstalled) stays quiet, while the chain
outruns it. `fiatless_chain_sync_lag_blocks` counts the blocks between the head
the stream last read from its node and the last block it scanned;
`fiatless_chain_sync_lag_seconds` is the age of that last block while the stream
is behind, and 0 at the head. A halted stream reports neither ([ScannerHalted](#scannerhalted)
pages), and neither does one that has not read its node's heads yet.

While a stream is behind, deposits on its network are credited late. Payouts
and sweeps go on while it is fewer blocks behind than the network's count of
confirmations, counted from the head it last read from its node, and they act
only on blocks it has scanned. At the count, or a block behind on a network
whose policy confirms by tag, both wait, spending no attempt, and they resume
by themselves once the stream is back inside it; the sweep planner plans
nothing there meanwhile. On BSC a stream a few blocks behind is ordinary:
its scanner polls every 3 s, so a drain opens about 7 blocks behind, under the
12-block count.

An EVM payout or sweep whose reservation meets the stream past its gate waits
for it up to 5 s inside its own tick, and its lane tries again at its next
tick. Each wait is logged at `INFO`, naming the gate, for example
`gate=scanner_lag required=12 scanner_lag=15`; the other gates are
`scanner_stale`, `halted`, `scanner_error` and `unprovisioned`, with the
checkpoint's `last_error` where it has one, and `unread` when the checkpoint
could not be read. `gate=none` means every clause
holds again: the lane's own check of its evidence against the reference block
refused (a rewind inside the count, or a balance that moved while it was read),
or the stream caught up as it was read. Neither the wait nor giving up fails
the lane, so a stream that stays behind shows here and in
[ScannerStreamStalled](#scannerstreamstalled), not in [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle). On Tron, Solana,
XRPL and Bitcoin a payout the stream holds back is logged at `INFO` each tick
as `a payout waits for the scanner` with its `lane` and `network_id`. A Solana
payout also waits, uncharged, as `a payout waits for the scanner's next block to
sign under` while the stream's last good step is more than 15 s old (after a
restart, or while it reads a slow block): its newest blockhash may be one the
cluster no longer takes. A sweep or gas top-up it holds back logs the
payout's line, and the sweep planner logs `sweep planning waits for the
scanner; the next pass plans` with its `network_id`.

```sql
SELECT blockchain_id, stream, observed_position - (next_position - 1) AS lag_blocks,
       clock_timestamp() - node_heads_observed_at AS since_heads, last_error
  FROM chain_sync_checkpoints
 WHERE halted_at IS NULL
 ORDER BY lag_blocks DESC NULLS LAST;
```

1. `last_error = 'evm_node_state_unavailable'` or
   `'evm_node_history_unavailable'`: the node no longer holds the state the
   next block's trace needs, or its receipts; `'evm_node_slower_than_run'`: it
   cannot read the next block inside the live scanner's 8 s run;
   `'evm_node_trace_failed'`: it served the next block and its receipts, not
   its trace; `'evm_node_response_too_large'`: it answered the next block or
   its receipts with more than 256 MiB, which no block below some 280M gas
   holds. The scanner waits on that block and never skips it; see [Waiting on
   the node](../connect/evm-nodes.md#waiting-on-the-node), [A gap no node
   serves](../connect/evm-nodes.md#reanchor) when no reachable node serves
   the gap, and [A block its node cannot
   trace](../connect/evm-nodes.md#untraceable-block) when no node traces the
   block.
   On Solana, `'solana_node_history_unavailable'`: the node, or one backend
   behind a pooled URL, does not hold the next slot. A slot counts as empty only
   when the next block the node lists names a parent below it; a node pruned past
   the slot, or restarted from a snapshot above it, lists later blocks as if the
   slot were empty, and their parents give it away. `task_health.last_error`
   names the slot, the block the node listed and that block's parent. A pool
   often answers from a backend that holds the slot at the next cycle, and the
   stream then moves on by itself. If it lasts, point `SOLANA_NODE_URL` at a node
   whose `getFirstAvailableBlock` is at or below `next_position`: an RPC with
   long-term (BigTable) storage, or your own node with a ledger that reaches back
   that far, and recreate the `api` (`docker compose --env-file
   /path/to/operator.env -f compose.yml up -d --force-recreate api`; a `restart`
   or a plain `up -d` can keep the old value). Do not move `next_position` by hand. A reorg walk
   that meets such a node waits the same way, as `'read_reorg_ancestor_failed'`,
   its `task_health.last_error` naming the slot and `SOLANA_NODE_URL`.
   `'bitcoin_node_response_too_large'`, `'solana_node_response_too_large'`,
   `'tron_node_response_too_large'` and `'xrpl_node_response_too_large'`: the
   node answered the next block with something no valid block holds, so the
   node or a proxy in front of it is likely broken. Bitcoin, Solana and XRPL
   blocks are read a transaction at a time, and a block of any size the
   protocol allows is read: the refusal is one transaction (on Bitcoin one
   input or output) larger than any valid one, more transactions than a block
   can hold, on XRPL one transaction listing more affected ledger entries than
   any metadata holds, or on Bitcoin one transaction of more inputs and outputs
   than a block can hold. On Tron it is a block or its transaction info past
   256 MiB, one listing more entries than its size holds in any valid answer,
   or a contract larger than the 500 KiB java-tron takes in a transaction.
   Point `BITCOIN_NODE_URL`, `SOLANA_NODE_URL`, `TRON_NODE_ADDRESS` or
   `XRPL_NODE_URL` at another node and recreate the `api` as above; if a
   healthy node answers the same, report it. On XRPL, `'decode_failed'` with
   `task_health.last_error` naming a `classic address`, or `'read_block_failed'`
   with it saying `AffectedNodes is listed twice`: the node answered the next
   ledger with something rippled never prints (an account with a character
   outside base58 or in another spelling, or one transaction's affected entries
   listed twice), so it or a proxy in front of it is broken.
   The stream waits on that ledger and reads nothing past it; point
   `XRPL_NODE_URL` at another node and recreate the `api` as above.
   `'bitcoin_node_block_unproven'`: the node answered the next block with one
   that does not prove itself, so the network never made it. Each block read
   is checked without trusting the node: its header must hash to the hash the
   node named, meet the target its bits name, and keep its parent's bits
   inside a retarget period (at most a fourth of the work at a retarget); its
   transactions' bytes must hash to their txids and their txids to the
   header's merkle root, and outputs are read from those bytes.
   `task_health.last_error` names which check failed. The node, or a proxy or
   a hop in front of it, is broken or lying: point `BITCOIN_NODE_URL` at a
   node you trust, over TLS or on your own network, and recreate the `api` as
   above. The stream resumes at the block it stopped on. A history read that
   meets such a block fails its wallet's job as
   `history_bitcoin_malformed_observation`: once the node is fixed, run
   `fiatless history-resume` for each wallet `fiatless history` lists as
   failed.
   `'solana_node_answer_malformed'`: the node answered getBlock with an error
   or a second result after the block, which JSON-RPC forbids, or with a block
   that carries no transaction list, a null one or two, where Agave sends
   exactly one (`[]` for a block of none), so a proxy or pool in front of the
   node is broken. The block's transactions are never counted twice, and a
   block is never taken as empty because its list went missing: the read ends
   there and the same block is read again at the next cycle. Point
   `SOLANA_NODE_URL` at another node and recreate the `api` as above.
   `'solana_node_height_discontinuous'`: the node gave the next block a
   `blockHeight` other than its parent's plus one, or none after a parent that
   had one. Each produced block adds exactly one height, and payouts and sweeps
   count a blockhash's age in the heights the scanner stored, so it takes no
   height a node did not earn block by block; `task_health.last_error` names
   both heights. The scanner reads the same slot again every cycle and never
   skips it. A pool often answers from a sound backend at the next cycle; if it
   lasts, point `SOLANA_NODE_URL` at another node and recreate the `api` as
   above.
   `'solana_node_slower_than_lease'`: no block finished inside the Solana
   scanner's 90 s lease, so the node, or the link to it, cannot deliver the next
   block in time. The scanner reads the same block again every cycle and never
   skips it. The largest block the protocol allows is about 5 GB of JSON in the
   rendering the scanner reads: at 1 Gbit/s that alone takes about 40 s, and a
   slower link never finishes it. The `api` decodes it on four cores in about
   20 s, so a host without four free cores can also be the cause. Point
   `SOLANA_NODE_URL` at a node on the same host or network as the `api` (your
   own RPC node), give the `api` its cores, recreate the `api` as above, and the
   stream resumes at the block it stopped on.
2. Throughput: the chain makes blocks faster than the stream reads them within
   its node's request budget (`*_RPS`, and on EVM `*_SCANNER_PREFETCH_DEPTH`).
   Raise it within the provider's limit and recreate the `api` as above;
   [Nodes](../connect/nodes.md) and each chain's page give the rate each
   network needs. On Solana
   the stream costs one `getBlock` a block and about one `getLatestBlockhash` a
   second for its head. Mainnet makes about 2.5 blocks a second and devnet about
   4.2, so `SOLANA_RPS` must stay above about 5.5 on devnet and 3.5 on mainnet,
   with room to catch up after an outage: against a node answering `getBlock`
   in 0.3 to 1 s it caught up from 600 blocks behind at about 9 blocks a second
   with `SOLANA_RPS` 40, and at about 4 under a cap of 6 `getBlock` a second. A
   provider's cap per method binds whatever `SOLANA_RPS` says: set `SOLANA_RPS`
   at or below the plan's `getBlock` cap, because past a cap the node answers
   429 with a `Retry-After` that stops every call until it ends (at 10 under a
   cap of 6 the stream fell behind devnet; at 6 it kept pace), and the public
   devnet node allows 6 in 10 s, about 0.6 blocks a second, far below the
   cluster's rate. The stream
   waits out a `Retry-After` without failing a run; a pause that outlasts what
   is left of the run (45 s) fails it, the checkpoint's `last_error` reading
   `read_heads_failed` or `read_block_failed` and `task_health.last_error`
   `the Solana node asked, with a 429's Retry-After, not to be called before <time>`,
   until the pause ends. Point `SOLANA_NODE_URL` at a plan that covers
   the cluster's rate. These figures are the stream's alone. `SOLANA_RPS` is
   each Solana client's own rate, and the history lane has its own client
   reading `getBlock` too: beside a second client making 2 `getBlock` a second
   under the same cap of 6, the stream read 2.65 of devnet's 4.2 slots a second
   and fell behind, so while wallets' histories are walked keep the sum under
   the cap. Keeping pace is not enough for payouts: with Solana's one
   confirmation a payout is admitted only while the stream sits at its node's
   head. Against a paced test node (2026-11-21, one slot in 25 skipped), a node
   answering `getBlock` in 50-150 ms at mainnet's pace admitted payouts 85% of
   the time; 150-400 ms at devnet's pace, 14%; 0.3-1 s at mainnet's pace under
   a cap of 6, 2%, though the stream kept pace, 1 to 5 slots behind. A node
   that answers a block well inside a slot, your own on the same host or
   network, keeps Solana payouts flowing.
3. A long restart or outage leaves a backlog the stream drains by itself;
   `lag_blocks` falls while it does.

Never move `next_position` by hand: the blocks it skips carry deposits.

Neither gauge sees a node that serves a frozen head: the stream sits at that
head with both at 0. When payouts stop landing ([PayoutNotOnChain](payouts.md#payoutnotonchain)), compare
`observed_position` with a public explorer.

## ScannerHalted {#scannerhalted}

A scanner stream stopped itself on something it must not guess about: heads that
fail validation, a reorg deeper than the network's confirmations, a node whose
head is far below the block the stream stopped at
(`node_head_below_checkpoint`), or two observations of one block that disagree.
A halt never clears by itself. Nothing on the network is ingested, it issues no
new customer address, and its payouts and sweeps wait; every other network runs.
Follow [Halted scanner](../incidents/halted-scanner.md): record the halt's
reason, establish what caused it, and only then clear it on the network's page.

## ChainBlocksPastTheirWindow {#chainblockspasttheirwindow}

Each network keeps its newest blocks, its window
(`fiatless_chain_blocks_window`: twice the deepest rewind its scanner follows
plus its confirmations, at least 256), every block from its safe and finalized
tags up, its oldest block, and each older block a stored row names
(`fiatless_chain_blocks_referenced`). A retention task per network deletes the
rest every 10 minutes, 5,000 blocks a statement with a pause between, and logs
each run: `pruned the network's blocks below its window`, with what it deleted
and what it holds (`fiatless_chain_blocks`).

This fires when a network holds ten windows more than its rows name:

- Its task fails: [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle) names it, and its log says why.
- A safe or finalized tag stopped moving: every block above it stays until it
  moves. Compare the checkpoint's tags with its next block:

  ```sql
  SELECT stream, next_position, safe_position, finalized_position
    FROM chain_sync_checkpoints WHERE blockchain_id = '<network id>';
  ```

  A tag far below `next_position` is the network's finality stalled, or its node
  reporting an old one; it clears once the tag moves.
- Its first run on a database that kept every block: it deletes about 10,000
  blocks a second and goes on at once while there are more; it clears by itself.

An open recovery hold pauses every network's prune, since its readings read
blocks around its opening; accepting the hold resumes it. PostgreSQL reuses the
space the deleted blocks free; to return it to the disk, run
`VACUUM (FULL) chain_blocks` in a maintenance window (it locks the table).
