---
title: "History"
---

# History

A deposit address's freshness check and the history reads behind it.

## WalletHistoryNeverCompletes {#wallethistorynevercompletes}

The silent failure. A deposit wallet whose `history_sync_status` is not
`completed` is skipped by **every** consolidation query, with no error
anywhere. The deployment runs its full sweep schedule, consolidates nothing,
and looks entirely healthy.

```sql
SELECT history_sync_status, count(*)
  FROM deposit_wallets WHERE status = 'active'
 GROUP BY 1;
```

A `failed` deposit wallet names its reason in `history_sync_failure_code`. Fix
the cause, then `fiatless history-resume -wallet <deposit wallet id>` requeues
it. A token admitted since the wallet was created is not a cause: the wallet
is enrolled and resumed as usual (see [Tokens](../run/tokens.md)). A wallet used
before Fiatless is not a fault to fix: see [UsedBeforeFiatless](#usedbeforefiatless) below.

A `pending` wallet waiting for its network's node to answer the freshness
probe is asked again every pass and charged nothing; the history task's
`task_health.last_error` names `history_<family>_node_unavailable`. A pass
that waits for its network's scanner logs `history enrollment waits` with the
network and the code, `history_checkpoint_unavailable`.

## UsedBeforeFiatless {#usedbeforefiatless}

A deposit wallet is swept automatically only if its address was fresh when
Fiatless created it. Every family but EVM checks this with one read of its
own node, in the history task's pass, never inside `POST /wallets`, and judges
the address at its creation floor (the scanner's position when the wallet was
created), so the customer's first deposit, which activates or funds the
address after that point, never counts against it:

| Family | Fresh at the floor | Read |
|---|---|---|
| EVM | nonce 0, no code, the balance the ledger credits (`history_evm_node_state_*`) | the node-state job |
| Tron | no account, or one java-tron stamps with a time at or after the floor block's | `GetAccount`, the floor block |
| XRPL | no account now, or none in the floor ledger | `account_info` twice |
| Bitcoin | no confirmed transaction at or below the floor | the Esplora index (`BITCOIN_HISTORY_INDEX_URL`) |
| Solana | no signature at or below the floor, and no account no listed signature explains | `getSignaturesForAddress`, `getBalance` |

Any other address fails with `history_address_used_before` (EVM: its own
codes) and the console shows it as **Used before Fiatless**. Its deposits are
credited as any other; it is never swept automatically, and `history-resume`
refuses it, because the activity at its floor does not go away. A wallet with
no creation floor is judged the same. An operator decides:

- move its coins with the key, outside Fiatless, or leave them; the treasury
  Count covers a balance that reaches the treasury;
- give the customer a new address: an install that started on a seed with
  used addresses keeps handing them out, so raise the next index past the used
  ones with `fiatless raise-deposit-index -network <uuid> -index <highest used>
  -operator <you> -reason "<where that number comes from>"`, which raises every
  network that derives from the same seed and path too and records an audit
  row for each, or move to a fresh seed.

[Addresses used before Fiatless](../security/custody.md#reused-addresses) says how to start an install on such a
seed, and what to do for an address already handed out.

```sql
SELECT id, blockchain_id, external_id, history_sync_failure_code
  FROM deposit_wallets
 WHERE status = 'active' AND history_sync_failure_code IN
       ('history_address_used_before', 'history_evm_node_state_nonce_nonzero',
        'history_evm_node_state_code_present', 'history_evm_node_state_balance_mismatch');
```

The check is sound only for keys nobody else ever held. It cannot see an
allowance granted by a signed permit (EIP-2612, or a TRC-20 with the same
permit): the spender submits the signature, so the owner's nonce stays 0 and
a Tron account stays unactivated. On Solana it trusts the node's address
index: a node whose index is pruned shows no old signatures, so a reused
address that still holds an old account and received again before its first
check reads as fresh; run Solana against a node with full address-index
retention. The treasury is outside the rule: its history is walked, and the
same standing-permission risk applies to it.

`history_bitcoin_response_too_large`, `history_evm_response_too_large`,
`history_solana_response_too_large`, `history_tron_response_too_large` and
`history_xrpl_response_too_large` are an answer larger than the history
reader takes, or an index page listing more rows than it was asked for,
refused by name rather than cut into malformed JSON. The same read would be
refused again, so the wallet fails at once instead of spending its attempts.
An Esplora page, XRPL's `account_tx` pages, and a Bitcoin, Solana or XRPL
node's block or ledger, are read a transaction at a time, so only a value no
valid answer holds is refused (past 256 MiB in an Esplora row, 64 MiB in an
XRPL transaction or a Bitcoin input or output, 1 MiB in a Solana transaction),
or an `account_tx` page of more than 1,000 transactions; a Tronscan
transaction page and a Tron node's block or transaction info are refused past
256 MiB, far above any answer about standard transactions, and a Tron node's
also when it lists more entries than its size holds in any valid answer or a
contract larger than a transaction; a Tronscan
page is refused when it lists more rows than were asked for, and an EVM node's
transaction or receipt past the client's ceiling. So the
node, the index or a proxy in front of it is broken:
point `BITCOIN_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL`, `SOLANA_NODE_URL`,
`TRON_NODE_ADDRESS`, `TRONSCAN_BASE_URL`, `XRPL_NODE_URL` or the EVM network's
node URL, whichever the code's family reads, at another one, recreate the
`api`, then run `fiatless history-resume` for the wallet.

A `running` wallet whose job waits to retry (`fiatless history` counts it under
`RETRYING`) names its last failed read in the job's `last_error`:

```sql
SELECT blockchain_id, attempt_count, max_attempts, last_error_at, last_error
  FROM history_backfill_jobs WHERE status = 'pending' AND last_error IS NOT NULL
 ORDER BY last_error_at DESC LIMIT 20;
```

A `*_provider_unavailable` whose `last_error` says `the provider stopped sending
its answer midway` is an index or node that went silent for 30 s (2 minutes
for a Bitcoin node) in the middle of an answer. A read that keeps receiving
runs on to the end of its attempt, however long its answer; only one that
receives nothing for that long is cut off. It is retried like any outage; if
it repeats, check the provider and the link to it.

`history_tron_provider_unavailable` naming `TRONSCAN_BASE_URL`, its host and
any HTTP status is Tronscan failing: a 401, 403, 429 or 5xx, DNS, TLS, or no
answer. `history_tron_index_behind_boundary` is Tronscan's index still below
the block a wallet's history stops at, and `history_tron_decoder_behind_revision`
a job frozen at a token listing this process has not adopted yet, which its
live scanner does on its next tick. None spends an attempt or fails a task
cycle: the wallet reads again at most five minutes apart and completes by
itself. Neither does `history_backfill_cancelled`, a read a restart or deploy
cut short. Fix `TRONSCAN_BASE_URL` or `TRONSCAN_API_KEY` if either is wrong and
recreate the `api`; otherwise wait the outage out.
`history_tron_tronscan_misconfigured` is Tronscan answering 404 or 400, a
`TRONSCAN_BASE_URL` that names no Tronscan API: it spends attempts. The same
`history_tron_provider_unavailable` without a host is a read past Tronscan,
usually the node at `TRON_NODE_ADDRESS`:
that spends attempts, and a wallet whose node cannot serve its range ends
`failed` for a decision.
Where the live scanner waits on a Tron node, a history read waits too and
spends no attempt, under the scanner's reason with `history_` in front:
`history_tron_node_logs_behind`, `history_tron_node_logs_unmatched`,
`history_tron_node_logs_too_many` and `history_tron_node_logs_unconfigured`
on a plan that serves only cheap reads
([Small plans](../connect/tron.md#small-plans)), and
`history_tron_node_plan_limited` as the plan turns cheap. So does
`history_tron_another_fork`, a node answering a transaction's outcome from
another block at its height, and so do `history_tron_node_info_unlisted` and
`history_tron_node_list_unrooted`, a node answering a block whose transactions
and their infos do not match its header. Most clear by themselves; a block of
more than 10,000 transfers of listed tokens, or a provider that refuses
`eth_getBlockByNumber`, waits until the plan or the provider changes, a
missing JSON-RPC address until `TRON_NODE_HTTP_URL` is set and the `api`
recreated, and a block that does not match its header until
`TRON_NODE_ADDRESS` names another node.

`history_block_not_canonical` is a history page that read a block the live
scanner does not hold: a block a reorg replaced, or a height the scanner has
not read again since a rewind. The page writes nothing (a credit at such a
block could never be reversed) and spends no attempt; it is read again by
itself once the scanner settles. If it lasts, `last_error` names both blocks:
check the network's checkpoint for a `halt_reason`
([Halted scanner](../incidents/halted-scanner.md)) and that its node
(`TRON_NODE_ADDRESS` or `<NETWORK>_NODE_URL`) answers from one fork, not a
pool whose backends disagree.

The same lane walks each network's main wallet (the treasury), whose state is
on `wallet_meta.history_sync_status`. It gates nothing that
sweeps, but until it is `completed` the console flags the treasury's balance as
partial and values none of it: an incomplete ledger of a mostly outbound
address sums to a number far above the truth. `fiatless history` lists a failed
main wallet beside the deposit wallets and
`fiatless history-resume -wallet <wallet_meta id>` requeues it.

A chain needs four lanes, not three: scanner, outbound, consolidation **and**
wallet history sync. A chain whose history lane is not
scheduled leaves every wallet at the default status forever and therefore sweeps
nothing. If a whole network is stuck, check that its history lane exists and is
scheduled — see
`fiatless_task_heartbeat_age_seconds{task=~"canonical-.*-history.*"}`. The task
is named `canonical-evm-history-backfill` for EVM (one global task covering
every admitted EVM network) and `canonical-<chain>-history-<network-id>` for
Bitcoin, Solana, Tron and XRPL (one per network).

## HistoryBackfillJobsDead {#historybackfilljobsdead}

Per-wallet history downloads that exhausted their attempts. The job is
`failed` and its wallet's history names `history_backfill_attempts_exhausted`:
nothing retries them, and those wallets will not consolidate.

```sql
SELECT blockchain_id, count(*), max(last_error)
  FROM history_backfill_jobs
 WHERE status = 'failed' AND last_error LIKE '%history_backfill_attempts_exhausted%'
 GROUP BY 1;
```

`last_error` names the read that spent the last attempt: `history backfill
failed with code history_backfill_attempts_exhausted: its last attempt failed
with code <code>`, then the setting and host where the code has one. Tronscan's
failures spend no attempt (see [WalletHistoryNeverCompletes](#wallethistorynevercompletes)), so they never
end a job here, apart from `history_tron_tronscan_misconfigured`, a 404 or 400
from a wrong `TRONSCAN_BASE_URL`. Fix the cause, then run `fiatless history` and, for each wallet
it lists, `fiatless history-resume -wallet <id> -operator <you> -reason <why>`:
the history task enrolls the wallet again at a fresh boundary. A resumed
wallet's history is no longer failed, so it leaves `fiatless history`'s `DEAD`
and the alert clears at once.
