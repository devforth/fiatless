---
title: "Halted scanner"
---

# Halted scanner

A canonical scanner halts itself when it observes something it must not guess
about — heads that fail validation, a reorg deeper than the confirmation
policy, a repeated ingestion conflict. The halt is deliberate and it is
terminal: `chain_sync_checkpoints.halted_at` is set, the lease is released, and
no replica claims the stream again. The scanner clears `halted_at` only on a
successful advance, and it can never advance again while halted.

That is by design. The chain stays frozen until a person decides it is safe to
continue, and this page is how that decision is carried out.
[ScannerHalted](../alerts/scanners.md#scannerhalted) pages while a stream is
halted.

## What a halt does and does not stop {#what-a-halt-stops}

- Ingestion for that chain stops. No new deposits are observed.
- It issues no new customer address: `createWallet` there answers `409` with
  `network_halted` and the halt's reason. Addresses issued before stay as they
  are.
- Money admission stops as well, and stays stopped after the halt is cleared:
  the canonical spend gate requires a fresh,
  non-stale, sufficiently advanced checkpoint. **Clearing `halted_at` alone
  never reopens spending.** Withdrawals resume only once the scanner has
  proven a fresh canonical head again. Until then the network's balances read
  `spendable` `false` and `available` `0` on every family, so the console shows
  nothing ready to pay out there.
- Other chains are unaffected. A halt is per-checkpoint.
- A process that starts while a checkpoint is halted composes that network
  anyway, as a running process keeps it: its lanes are scheduled, its live
  scanner fails every cycle with `canonical live scanner is halted`, and
  nothing ingests. Clearing the halt as below resumes it within a scan
  interval; no restart is needed. A restart does not compare an existing
  checkpoint with the node: a reorg that happened while the process was down,
  or a checkpoint resting past an empty Solana slot, is resolved by the
  restarted scanner exactly as by a running one, and only a reorg deeper than
  the configured depth halts it. A network halted because its node no longer
  holds its chain starts halted too, and `/readyz` names the halt under
  `money_lanes` to a key that holds `admin:metrics`.

## 1. Find the halt {#find-the-halt}

```sql
SELECT id, blockchain_id, stream, halted_at, halt_reason, last_error,
       next_position, observed_position, lease_owner, lease_expires_at
  FROM chain_sync_checkpoints
 WHERE halted_at IS NOT NULL
 ORDER BY halted_at;
```

Record `halt_reason` and `last_error` in the incident before doing anything
else. Clearing discards them.

## 2. Diagnose before clearing {#diagnose}

Clearing a halt without understanding it re-runs the scanner into the same
wall at best, and past a real inconsistency at worst. Work out which happened:

| `halt_reason` | What to establish before clearing |
|---|---|
| head validation failure | The node is healthy and serving the right network — check `chain_runtime_identities` against what the node reports. A node that switched networks must be replaced, not cleared past. |
| reorg deeper than the depth (`reorg_depth_exceeded`) | Which blocks were reorged out, and whether any `chain_transactions` on the orphaned branch were already credited. Reconcile those before clearing. A clear alone halts again: raise the confirmation count, then the depth, first ([A reorg deeper than the depth](#reorg-past-depth)). On Solana a node pruned, or restarted from a snapshot, past the scanner does not halt it: the scanner waits on it as `solana_node_history_unavailable` ([ScannerBehindHead](../alerts/scanners.md#scannerbehindhead)). |
| ingestion conflict (`canonical_content_conflict`) | Read the error text in the scanner's log, on its `task failed` line at `halted_at`: it names both versions, that is the event, the first value that differs as stored and as it came in, the block and the provider. Two sources disagreeing about one position is a data-integrity question, not a restart question. A reorg that re-includes a transaction in another block is not a conflict: the transaction takes that block's fee and outcome, and the events they decide. A conflict means two answers for the same block disagree, also when a reorg returns to that block and its payment has changed or is gone (`event` came in as `none`), a re-inclusion names another sender or recipient, or a block names a transaction whose inclusion elsewhere still stands. |
| lease/ownership error | Confirm no second replica is running with the same owner id. |
| `node_head_below_checkpoint` | The node's head is further below the checkpoint than any rewind the scanner follows, and the block it names there is not the one this network committed: the node holds another chain, such as a testnet that restarted from its genesis, or it lost this one and is syncing from scratch. Nothing moves on the network, and the halt stays until you clear it. Point the network's node setting at a node that holds this network's chain, or wait until a syncing node's head is past `next_position` again, then clear. The halt drops the stored finalized tag when it is above the node's head, and the tag binds again only at a block the scanner [still keeps](../connect/database.md#blocks-it-keeps): where finality trails the head by more than that (an OP-stack network or Arbitrum at the default `EVM_MAX_REORG_DEPTH`) it never does, and the network's treasury custody reading and deposit balance checks wait for it. There, before you clear, raise `EVM_MAX_REORG_DEPTH` until the blocks kept reach back past finality and recreate the api, then set it back once `chain_sync_checkpoints.finalized_position` is set again; or, on a test network, start it over from its banner instead of clearing. A testnet that restarted cannot continue on its old rows: its old addresses, payments and balances belong to the chain that is gone. Do not clear it: a security_admin starts it over from the red banner on the network's page, which removes the network's rows and keeps its treasury bound ([Start the network over](../security/custody.md#start-the-network-over-with-the-current-seed)). A restart before you decide keeps it halted. |
| `reorg_projection_failed` | The scanner's log names the reverted transaction and why its reorg case (a payout's, a sweep's or a gas top-up's) could not open. A deadlock (SQLSTATE 40P01), a serialization failure (40001) or a timeout does not halt: the rewind rolls back whole and is retried at the next run. Any projection error that halts is a defect to report before clearing, because the same rewind fails the same way. |

If the answer is "I do not know yet", the chain stays halted. That is the
state working as intended.

## 3. Clear the halt {#clear-the-halt}

In the console, open the network's page (Networks): a halted scanner shows
under Needs attention with when it stopped and why. Press **Clear halt** and
give what you established in step 2 as the reason. It takes
`custom:scanners.clear_halt`; no seeded role but `security_admin` holds it.

It refuses, changing nothing, when:

- the network's scanner is not halted: reload the page;
- a scanner still holds the lease: wait for `lease_expires_at`, then retry;
- the reason is blank.

The clear and its audit row (`chain_sync_checkpoint.clear_halt`) commit in one
transaction, so evidence cannot be lost while the effect survives. The
console's own row (`admin_console.scanners.clear_halt`), written before the
clear, names you.

### Rare cases {#clear-rare-cases}

#### A reorg deeper than the depth {#reorg-past-depth}

`reorg_depth_exceeded` means the scanner walked back as many blocks as its
depth setting allows and the node agreed with none of them. After a clear it
walks the same way and halts again, until the depth reaches past the replaced
blocks. Count them: compare these with a public explorer, newest first, until
a hash agrees.

```sql
SELECT position, block_hash FROM chain_blocks
 WHERE blockchain_id = '<network id>' AND status = 'canonical'
 ORDER BY position DESC LIMIT 200;
```

1. Raise the network's confirmation count above that number
   ([Changing a depth](../run/confirmation-depths.md#rotate-a-policy)): a
   network that replaces so many blocks takes back payments confirmed at fewer.
   The payments still confirming wait for the new count too.
2. Set the depth to at least that number and below the count, in
   `BITCOIN_CANONICAL_MAX_REORG_DEPTH` or `EVM_MAX_REORG_DEPTH`, and recreate
   the api:
   `docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`.
3. Clear the halt. The scanner takes the replaced blocks back and reads the
   ones that stand: a payment they carry confirms again at the new count, and
   one they lost is taken back.

A settled payout they lost keeps its status and opens a case
([OutboundReorgCasesOpen](../alerts/payouts.md#outboundreorgcasesopen)); one
failed on a proof from the replaced blocks may land after all
([FailedPayoutLanded](../alerts/payouts.md#failedpayoutlanded)). Bitcoin needs
step 1 first: a start leaves it out while the depth reaches the count
([Before anything else](../alerts/index.md#before-anything-else)).

Tron and Solana take no depth above their defaults (64 and 32), and XRPL has no
setting. Point such a network at another node and clear. If that node agrees
with the replaced blocks too, leave the halt and report it.

## 4. Verify recovery {#verify}

```sql
SELECT halted_at, scanner_stale, scanner_lag, last_successful_scan_at,
       next_position, observed_position
  FROM chain_sync_checkpoints WHERE id = '<id>';
```

Within a scan interval `last_successful_scan_at` should advance and
`scanner_stale` should become false, also when the process started while the
checkpoint was halted. If `halted_at` is set again, the underlying cause was
not resolved — go back to step 2 and do not clear again without a new finding.

Confirm the audit trail:

```sql
SELECT actor_id, occurred_at, before_state, metadata
  FROM audit_events
 WHERE target_type = 'chain_sync_checkpoint' AND target_id = '<id>'
 ORDER BY occurred_at DESC;
```

## A Tron contract the scanner cannot read

The Tron scanner reads every contract body the way java-tron's own parser does
(protobuf-java 3.25.8, the version java-tron pins). A body that parser refuses
cannot be in a block java-tron executed, so a block that holds one means this
release reads Tron differently from the node. That is a defect to report, not
traffic to skip, and the scanner does not guess. It does not set `halted_at`;
it fails the block every cycle
([LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle)), the checkpoint's
`last_error` reads `tron_contract_unreadable`, and `task_health.last_error`
names the block number, its hash and the transaction:

```
tron_contract_unreadable: Tron block 72441760 0000000004515fa0…: decode Tron transfer contract 9c78f385…: protobuf-java refuses this encoding: …
```

An internal transaction under a note this release cannot classify, one a
later java-tron release may add, is refused the same way and under the same
reason, with `last_error` ending `under a note "<note>" this decoder cannot
classify`. It goes through the same door below.

Every Tron money lane waits behind that block: later deposits go unseen, and
payouts and sweeps stay fenced by the stale checkpoint. A history job that
reaches the block waits too, as `history_tron_contract_unreadable`, spending
no attempt.

The door is to prove, from the node's own view and never from this decoder's,
that the transaction moves nothing of this deployment's, then let the scanner
skip exactly that transaction. Do not compare the node's answers with the
wallets by eye: they name a TRC-20 payment's recipient only in hex, in a log
topic and in the call's ABI data, while the wallets store Base58, so such a
payment to a customer never matches and would be skipped uncredited.

1. Run the check in the `api` container, against the
   HTTP API of a java-tron node of this network (port 8090 on a node of your
   own; on mainnet `https://`, or plain `http` only to a loopback or private
   address):

   ```sh
   fiatless-cli tron-unreadable-check -tx <transaction id> -block <block hash> \
     -node <node HTTP API>
   ```

   A URL that carries a provider key does not go in `-node`, since every local
   user can read a command's arguments: leave the flag out and give it in
   `FIATLESS_TRON_TRACE_NODE_URL`, or in a file on this host named by
   `FIATLESS_TRON_TRACE_NODE_URL_FILE`. `fiatless-cli` hands it to the command
   by name ([Run a command](../install/deploy.md#commands)).

   It asks the node `gettransactionbyid` and `gettransactioninfobyid` with
   `"visible": true`, and `getblockbalance` for the block: the contract's
   fields as java-tron decoded them, the transaction's fee, logs and internal
   transactions, and every TRX balance it changed. It finds every address in
   them, Base58 or hex (a topic's or ABI word's last 20 bytes, a `41…` value,
   20 bytes packed anywhere), compares each with the addresses the scanner
   tracks on the network, and prints each with where it was found. It names
   no node URL, only its host.

   The balance trace is the only complete record of the TRX a contract call
   moved, so the check needs it. Nile's TronGrid (`https://nile.trongrid.io`)
   answers all three. Mainnet's (`https://api.trongrid.io`) answered every
   `getblockbalance` probed with "This block does not exist": on mainnet use a
   java-tron node of your own whose
   `storage.balance.history.lookup` was `true` when it processed the block.
   The node records traces only for blocks it processes with the setting on,
   so start one from a database snapshot taken before the block, with the
   setting on, and let it sync past it.
2. It refuses, and nothing may be passed, when:
   - a tracked address appears: the transaction moves this deployment's money,
     so it must be read, not skipped. Report it and wait for a release that
     reads it;
   - the node lacks an answer, serves another network, or holds the
     transaction in another block than the one the scanner names: point
     `-node` at a node that gives all three for that block.
3. No tracked address: record its output and the node's three answers in the
   incident, with the node's HTTP API URL pasted at `read`, so no command line
   shows a key in it (curl 8.3 or later):

   ```sh
   read -rs NODE_URL && export NODE_URL
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/gettransactionbyid' -d '{"value":"<transaction id>","visible":true}'
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/gettransactioninfobyid' -d '{"value":"<transaction id>","visible":true}'
   curl -s -X POST --variable %NODE_URL --expand-url '{{NODE_URL}}/wallet/getblockbalance' -d '{"hash":"<block hash>","number":<block number>,"visible":true}'
   unset NODE_URL
   ```

   Then set `TRON_CANONICAL_PASS_UNREADABLE=<transaction id>@<block hash>`
   (comma-separate several) and recreate the api with `docker compose
   --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api` (a `restart`
   keeps the old environment file, so the scanner never sees the entry). A
   malformed entry leaves Tron out at startup, with the reason in the log,
   while the other chains run.

The scanner then skips that transaction alone, only in that block and only
while it stays unreadable: the block's other transactions are read as usual,
a release that can read it decodes it again, and a reorg that moves it to
another block stops the scanner for a new proof. Within a scan interval
`last_error` clears and `last_successful_scan_at` advances. Only an unreadable
body or an unclassified note can be passed; any other refusal of a Tron block
is a different finding.
Remove the entry once a release reads the transaction.

## A Solana transaction the scanner cannot read

The Solana scanner decodes no transaction itself. It asks the node for the
validator's own parse of each one (`getBlock` in encoding `json` with
`transactionDetails` `accounts`): its signatures, and every account key in the
order its balances use, lookup-table keys included. A transaction the node
renders without a readable first signature, with an account key or a token
balance's mint or owner that is no 32-byte base58 address, or with metadata
of another shape, cannot be credited to anyone. The scanner does not
guess and does not set `halted_at`; it fails the block every cycle
([LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle)),
the checkpoint's `last_error` reads `solana_transaction_unreadable`, and
`task_health.last_error` names the slot, the block hash, the transaction's
index in the block and its signature:

```
solana_transaction_unreadable: Solana slot 467234496 block 79paNCbA3zdv… transaction 4 2mNn4cvz…: account key 9 "…": …
```

Every Solana money lane waits behind that block: later deposits go unseen, and
payouts and sweeps stay fenced by the stale checkpoint. A history job that
reaches the block waits too, as `history_solana_transaction_unreadable`,
spending no attempt.

1. Point `SOLANA_NODE_URL` at another provider's node and recreate the api
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`;
   a `restart` or a plain `up -d` can keep the old value). A node, or a proxy in front of it,
   that mangles its answers is the likely cause: if the other node renders the
   block readably, the chain moves on and nothing else is needed.
2. Every node renders it the same: this release cannot read a transaction the
   cluster executed. Report it, and prove from the node's own parse that it
   moves nothing of this deployment's, in the api's environment
   (`-network` is the checkpoint's `blockchain_id`):

   ```sh
   fiatless solana-unreadable-check -network <network_id> -tx <signature> -block <block hash>
   ```

   It asks the configured node for the transaction (`getTransaction` in
   `jsonParsed`) and for its finalized block, and compares every account key
   (lookup-table ones included), every token balance's `owner` (a token
   deposit credits the owner, which is not one of the keys) and any address
   anywhere in the answer with the addresses the scanner tracks on that
   network. It prints each address with where it was found, and writes nothing.
3. It refuses, and nothing may be passed, when:
   - a tracked address appears: the transaction moves this deployment's money,
     so it must be read, not skipped. Wait for a release that reads it;
   - an account key or a token balance's owner is no address it can compare,
     or the node holds the transaction in another block than the one named.
4. No tracked address: record its output and the node's two answers in the
   incident, with `SOLANA_NODE_URL` pasted at `read`, so no command line shows
   a key in it (curl 8.3 or later):

   ```sh
   read -rs NODE_URL && export NODE_URL
   curl -s --variable %NODE_URL --expand-url '{{NODE_URL}}' -X POST -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"getTransaction","params":["<signature>",{"encoding":"jsonParsed","commitment":"finalized","maxSupportedTransactionVersion":1}]}'
   curl -s --variable %NODE_URL --expand-url '{{NODE_URL}}' -X POST -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"getBlock","params":[<slot>,{"commitment":"finalized","transactionDetails":"signatures","maxSupportedTransactionVersion":1,"rewards":false}]}'
   unset NODE_URL
   ```

   Then set `SOLANA_CANONICAL_PASS_UNREADABLE=<signature>@<block hash>` (base58
   as the node prints them, or 0x-hex; comma-separate several) and recreate the
   api as in step 1. A malformed entry leaves Solana out at startup, with the
   reason in the log, while the other chains run.

The scanner and the history lane then skip that transaction alone, only in that
block and only while it stays unreadable: the block's other transactions are
read as usual, a release that can read it reads it again, and a reorg that moves
it to another block stops the scanner for a new proof. Within a scan interval
`last_error` clears and `last_successful_scan_at` advances. Only an unreadable
transaction can be passed; any other refusal of a Solana block is a different
finding. Remove the entry once a release reads the transaction.

## An EVM block no node can trace

An EVM scanner whose checkpoint `last_error` reads `evm_node_trace_failed` got
the block and its receipts, but no node finishes its trace. It does not halt
either. Its door is `fiatless evm-untraceable-pass`
([CLI](../reference/cli.md#evm-untraceable-pass)); what its node must answer
is in [EVM nodes](../connect/evm-nodes.md#waiting-on-the-node).

## What is deliberately not offered {#not-offered}

Nothing clears a halt by itself, and no command does: only a person on the
network's page in the console, who holds `custom:scanners.clear_halt`. The
operator API's clear (`clearNetworkHalt`) takes the id of the audit row the
console recorded for that person a few minutes before, for that network and
reason, and each such row clears once, so a key alone, or an automation
retrying a failed call, cannot clear a halt. Clearing a halt is an accountable
human decision about ledger integrity.
