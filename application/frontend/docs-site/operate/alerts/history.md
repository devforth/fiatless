---
title: "History"
---

# History

The check that a customer address was new when Fiatless created it, and the history reads behind it.

## WalletHistoryNeverCompletes {#wallethistorynevercompletes}

A customer address has waited six hours for its history to complete. Such an address is credited but never swept, and no
error shows it.

```sql
SELECT history_sync_status, history_sync_failure_code, count(*)
  FROM deposit_wallets WHERE status = 'active' GROUP BY 1, 2;
SELECT blockchain_id, status, attempt_count, max_attempts, last_error_at, last_error
  FROM history_backfill_jobs WHERE status IN ('pending', 'failed') AND last_error IS NOT NULL
 ORDER BY last_error_at DESC LIMIT 20;
```

1. **Many wait on one network, with no error.** Its history lane does not run or fails: find `canonical-%history%` in
   `task_health` ([LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)).
2. **They wait with an error.** The node or the index does not answer. Fix it: they read again within five minutes and
   complete by themselves.
3. **They `failed`.** The code names the cause ([below](#history-codes)). Fix it, then enrol each again with
   `history-resume`, as under [HistoryBackfillJobsDead](#historybackfilljobsdead).

An address used before Fiatless is not a fault and does not raise this: see
[UsedBeforeFiatless](#usedbeforefiatless).

## HistoryBackfillJobsDead {#historybackfilljobsdead}

On the network the alert names, the history read of a customer address or of the treasury spent its last attempt and
failed. Nothing reads it again by itself. Such an address is credited but never swept; for a treasury, the network's page
says **History failed**.

1. Run `fiatless history`. `DEAD` counts them per network, and the list below it gives each one's id and last error. Look
   for `history_backfill_attempts_exhausted`; `(main wallet)` marks a treasury.
2. The last error names the read that failed, and often the setting and the host. Fix that first: usually the node or the
   history index does not answer, or does not serve the whole range ([Codes](#history-codes)).
3. Enrol each one again:

   ```
   fiatless history-resume -wallet <id> -operator <you> -reason "<why>"
   ```

The history lane reads it again with new attempts, and the alert clears at the next scrape.

## UsedBeforeFiatless {#usedbeforefiatless}

Fiatless sweeps an address by itself only if it was new when Fiatless created it. An address with an earlier life could
hold a permission someone else was given over its money. It fails with `history_address_used_before` (on EVM
`history_evm_node_state_nonce_nonzero` or `history_evm_node_state_code_present`), and the console shows **Used before
Fiatless**. Its deposits are credited as usual, it is never swept, and `history-resume` refuses it.

- Move its coins with the address's own key, or leave them there. **Count** on Home credits what reaches the treasury.
- Give the customer a new address. An install on a seed with used addresses keeps handing them out, so raise the next
  index past them:

  ```
  fiatless raise-deposit-index -network <uuid> -index <highest used> -operator <you> -reason "<where that number comes from>"
  ```

[Addresses used before Fiatless](../security/custody.md#reused-addresses) says how to start an install on such a seed.

`history_evm_node_state_balance_mismatch` is another case: the node holds a different balance at the address than Fiatless
credited. [WalletHistoryNeverCompletes](#wallethistorynevercompletes) counts it, and `history-resume` accepts it and
compares the two again. If it fails the same way, coins reached the address before Fiatless did, or in a way no decoder
records: treat it as an address used before.

## Codes {#history-codes}

| Code | What to do |
|---|---|
| `history_bitcoin_response_too_large`, `history_evm_response_too_large`, `history_tron_response_too_large`, `history_xrpl_response_too_large` | The node or index gave an answer no valid data has. Use another one, then `history-resume` |
| `history_tron_tronscan_misconfigured` | `TRONSCAN_BASE_URL` names no Tronscan API |
| `history_tron_provider_unavailable`, `history_tron_index_behind_boundary` | Tronscan or the Tron node is failing or behind. Check `TRONSCAN_BASE_URL` and `TRONSCAN_API_KEY`, else wait |
| `history_tron_node_logs_unconfigured` | Set `TRON_NODE_HTTP_URL` ([Small plans](../connect/tron.md#small-plans)) |
| `history_block_not_canonical` | A reorg is settling. If it lasts, the node's backends disagree, or the scanner [halted](../incidents/halted-scanner.md) |
