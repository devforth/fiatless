---
title: "Sweeps"
---

# Sweeps

Deposits that do not reach the treasury. Payouts spend the treasury only, so a stopped sweep ends as stopped payouts.

## DepositsNotSwept {#depositsnotswept}

A confirmed deposit has waited six hours for a sweep. The money is safe at its address. The alert covers deposits of the
last seven days, on networks whose **Auto sweep** is on. An address with [a payment that waits for the
merchant's answer](payouts.md#payments-that-wait) is left out, and all its deposits then wait from the last answer.

On EVM, Tron, Solana and XRPL this lists each waiting deposit with its newest sweep and what the planner last said:

```sql
-- The newest sweep and planner verdict behind each deposit not swept
SELECT deposit.id AS deposit_wallet_id, deposit.address, deposit.history_sync_status,
       credit.chain_asset_id, chain_tx.confirmed_at,
       (SELECT sweep.status || coalesce(' ' || coalesce(sweep.failure_code, sweep.last_error), '')
          FROM withdrawals AS sweep
         WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
           AND sweep.kind = 'sweep' AND sweep.payment_hold_id IS NULL
         ORDER BY sweep.created_at DESC LIMIT 1) AS newest_sweep,
       (SELECT verdict.verdict || ' at ' || verdict.decided_at
          FROM sweep_verdicts AS verdict
         WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id)
           AS newest_verdict
  FROM chain_effects AS credit
 CROSS JOIN LATERAL (
     SELECT chain_transaction_id, status, finality FROM chain_events WHERE id = credit.event_id OFFSET 0) AS event
 CROSS JOIN LATERAL (
     SELECT confirmed_at, state FROM chain_transactions WHERE id = event.chain_transaction_id OFFSET 0) AS chain_tx
  JOIN deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
  LEFT JOIN payment_holds AS own ON own.chain_transaction_id = event.chain_transaction_id
        AND own.deposit_wallet_id = deposit.id AND own.chain_asset_id = credit.chain_asset_id
 WHERE credit.blockchain_id = '<network id>' AND credit.created_at > now() - interval '7 days'
   AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized') AND chain_tx.state = 'confirmed'
   AND EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
                WHERE policy.chain_asset_id = credit.chain_asset_id AND policy.enabled)
   AND NOT EXISTS (
       SELECT 1 FROM withdrawals AS sweep
        WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
          AND sweep.kind = 'sweep' AND sweep.status = 'confirmed' AND sweep.payment_hold_id IS NULL
          AND sweep.created_at > GREATEST(chain_tx.confirmed_at, own.answered_at))
   AND NOT EXISTS (
       SELECT 1 FROM sweep_verdicts AS verdict
        WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
          AND verdict.verdict IN ('zero_balance', 'below_threshold')
          AND verdict.decided_at > GREATEST(chain_tx.confirmed_at, own.answered_at))
   AND own.status IS DISTINCT FROM 'returned'
   AND NOT EXISTS (
       SELECT 1 FROM payment_holds AS hold JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
        WHERE hold.deposit_wallet_id = deposit.id AND hold.status NOT IN ('released', 'returned')
          AND payment.state <> 'reverted')
 ORDER BY chain_tx.confirmed_at
 LIMIT 50;
```

**Sweep now** on the network's page plans at once and says why each address was left out. Find the reason:

| You see | What to do |
|---|---|
| `history_sync_status` is not `completed`, `not_checked_yet` | [WalletHistoryNeverCompletes](history.md#wallethistorynevercompletes) |
| `used_before_fiatless` | Never swept by itself: [UsedBeforeFiatless](history.md#usedbeforefiatless) |
| No sweep and no verdict | Nothing plans the network. Its page says why: no sweep policy for the coin, or the reason after `sweeping nothing on these networks`. On an EVM network the gas price may be over **Fee limits**: planning then stops until it falls |
| `payment_waits` | A payment at the address waits for the merchant's answer ([the list](payouts.md#payments-that-wait)). Nothing to do |
| `below_minimum` | The address cannot send more than the policy's minimum. Nothing to do |
| `in_flight`, or a sweep `queued` or `broadcast` | A sweep is on its way. `last_error` says what it waits for ([the table](#queued-sweeps)) |
| `set_aside` | [LaneItemSetAside](payouts.md#laneitemsetaside), or [DepositKeyDerivesAnotherAddress](#depositkeyderivesanotheraddress) |
| `token_refused`, `token_refuses_the_transfer` | The coin's issuer froze that address. Settle it with the issuer and the merchant; it is swept by itself once it is free |
| `treasury_refuses`, `token_refuses_the_treasury` | The issuer froze the treasury or paused the coin. Payouts of the coin stop too. Settle it with the issuer |
| `fee_payer_short`, `waiting` | The treasury is short of the native coin ([below](#sweepswaitingfornativefunds)), or the node or scanner is behind |
| `fee_above_cap`, `network_fee_above_limit` | The fee is above your limit. Wait, or raise it ([PayoutsOverTheFeeLimit](payouts.md#payoutsoverthefeelimit)). An address left out as `fee_above_cap` is planned again within an hour after that, or at once with **Sweep now** |
| `sweep_stale`, `sweep_not_admitted`, `source_refuses_the_sweep` | Nothing was sent or charged. The next pass plans again within an hour |

If the lanes succeed and the backlog still grows, deposits come faster than one sweep a run
([How fast the lanes go](../run/money-lanes.md#lane-pace)). Send the treasury money from outside and press **Count** on
Home, so payouts go on meanwhile.

On Bitcoin, a deposit is a coin. This lists those no consolidation took; then see
[BitcoinConsolidationStalled](#bitcoinconsolidationstalled):

```sql
-- The Bitcoin deposit coins no consolidation took
SELECT coin.txid, coin.vout, coin.address, coin.amount_sat, creator.confirmed_at, coin.created_at AS ingested_at
  FROM bitcoin_utxos AS coin
  JOIN deposit_wallets AS deposit ON deposit.address = coin.address AND deposit.blockchain_id = coin.blockchain_id
 CROSS JOIN LATERAL (
     SELECT confirmed_at, state FROM chain_transactions WHERE id = coin.chain_transaction_id OFFSET 0) AS creator
 WHERE coin.blockchain_id = '<network id>' AND coin.status = 'available' AND creator.state = 'confirmed'
   AND coin.created_at > now() - interval '7 days'
   AND NOT EXISTS (
       SELECT 1 FROM payment_holds AS hold JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
        WHERE hold.deposit_wallet_id = deposit.id AND hold.status NOT IN ('released', 'returned')
          AND payment.state <> 'reverted')
 ORDER BY creator.confirmed_at
 LIMIT 50;
```

### What a queued sweep waits for {#queued-sweeps}

It spends no attempt and goes on by itself.

| `last_error` | What to do |
|---|---|
| `treasury_funds_insufficient`, `treasury_rent_exempt_minimum_insufficient`, `insufficient_balance` | Send the treasury the native coin, then **Count** on Home |
| `deposit_nonce_unproven` | On EVM, someone else signed with that address's key, or the node answers a wrong count. The log names the address and the next step. If you did not send that transaction: [a leaked seed](../incidents/compromise.md#seed) |
| `treasury_token_account_unusable` | On Solana, the treasury's own token account is frozen or not the treasury's. Settle it with the issuer |
| `treasury_requires_destination_tag`, `treasury_requires_deposit_authorization` | On XRPL, clear that flag on the treasury: an AccountSet with `ClearFlag` 1 or 9 |
| `treasury_account_unfunded` | On XRPL, send the treasury the base reserve from outside |
| `fee_below_node_floor` | On XRPL, raise `XRPL_OUTBOUND_FEE_DROPS`, or wait |
| `network_fee_above_limit` | The fee rose after the sweep was planned. It goes on once the fee falls; nothing else at that address is swept until then |

### SweepsWaitingForNativeFunds {#sweepswaitingfornativefunds}

Every sweep's fee comes out of the treasury's native coin (TRX, ETH, BNB, SOL, XRP), as the ledger counts it. Payouts pay
their fees from the same balance, so a gateway paid in tokens runs short of it.

```sql
SELECT account.blockchain_id, asset.asset_key,
       (SELECT coalesce(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0)
          FROM ledger_postings AS posting WHERE posting.ledger_account_id = account.id) AS posted,
       (SELECT coalesce(sum(hold.amount), 0)
          FROM active_ledger_holds AS hold WHERE hold.ledger_account_id = account.id) AS held
  FROM ledger_accounts AS account
  JOIN chain_assets AS asset ON asset.id = account.chain_asset_id
 WHERE asset.standard = 'native';
```

Send the network's native coin to its treasury address, then press **Count** for it on the console's Home page. The
waiting sweeps go out by themselves.

### DepositKeyDerivesAnotherAddress {#depositkeyderivesanotheraddress}

The seed this `api` runs does not derive a customer address it recorded, so nothing can sign for that address's money. The
money stays there and nothing is charged.

```sql
SELECT quarantine.blockchain_id, deposit.address, wallet.derivation_path, quarantine.chain_asset_id,
       quarantine.quarantined_at
  FROM lane_item_quarantine AS quarantine
  JOIN deposit_wallets AS deposit ON deposit.id = quarantine.item_id
  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
 WHERE quarantine.quarantined_at IS NOT NULL AND quarantine.failure_code = 'deposit_key_mismatch'
 ORDER BY quarantine.quarantined_at;
```

Restore the seed and passphrase that issued the address, [recreate the `api`](../install/configuration.md#apply-a-change),
then press **Return** beside the item on Home. If your install never issued the address, someone wrote it into the
database: [the database is compromised](../incidents/compromise.md#database).

## BitcoinConsolidationStalled {#bitcoinconsolidationstalled}

A Bitcoin consolidation has waited two hours without being sent. One run is in flight per network, so no deposit reaches
the treasury until it ends, and payouts stop once the treasury's coins are spent.

```sql
SELECT run.id, run.payment_hold_id, run.status, run.attempt_count, run.max_attempts, run.failure_code,
       intent.txid, intent.fee_rate_sat_per_vbyte, attempt.status, attempt.started_at
  FROM bitcoin_sweep_runs AS run
  LEFT JOIN bitcoin_sweep_intents AS intent ON intent.run_id = run.id
  LEFT JOIN bitcoin_sweep_broadcast_attempts AS attempt ON attempt.sweep_intent_id = intent.id
 WHERE run.status IN ('queued', 'signing', 'broadcast')
 ORDER BY intent.created_at, attempt.started_at;
```

- **A `payment_hold_id`.** The run is no consolidation: it sends that [held payment](../../held-payments.md) to the address
  the merchant named, holds up no other run and does not count for this alert.
- **No `txid`.** Nothing is signed. The node does not answer or gives no fee estimate: fix it. Or its estimate is above
  `BITCOIN_OUTBOUND_MAX_FEE_RATE` ([PayoutsOverTheFeeLimit](payouts.md#payoutsoverthefeelimit)): the run goes out once it
  falls. Neither costs the run anything.
- **Signed, and the node refuses it.** A run whose every send was refused gives its coins back by itself
  (`every_send_refused`), and so does one whose coin was spent elsewhere (`coins_spent_elsewhere`). The next run takes
  them.
- **Nothing is tried.** **Hold sends** is on, or a recovery is open ([RecoveryHoldOpen](recovery.md#recoveryholdopen)).
  Both hold consolidations too.

A run takes at most 200 coins, about 2,600 to 4,800 deposits a day. It leaves out coins worth less than their own fee, and
opens only once deposits reach `BITCOIN_SWEEP_MINIMUM_SAT`.

## BitcoinConsolidationNotConfirming {#bitcoinconsolidationnotconfirming}

A Bitcoin consolidation has been in flight for 12 hours, sent or not, and has not confirmed. Left alone
it may never confirm, and until it ends no other run opens. Payouts go on only while the treasury still has coins.

1. Run the query under [BitcoinConsolidationStalled](#bitcoinconsolidationstalled). If the run stays `queued` or
   `signing`, the node never took it: go on there.
2. A `broadcast` run is in no block because its fee is too low. The lane sends the same bytes again every 30 minutes, and
   from two hours on it signs a dearer version when the node's estimate is above the run's rate
   (`fee_rate_sat_per_vbyte`). Check that the node is at the chain's head and gives a true estimate.
3. To push it, raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the run's rate and
   [recreate the `api`](../install/configuration.md#apply-a-change). Payouts pay that rate too, so set it back once the
   run confirms.

Every version spends the same coins, so only one of them can land.

## Rare cases {#rare-cases}

**A token in a second account on Solana.** Anyone can open another token account that a wallet owns and pay into it. The
deposit is credited, but a sweep, like a payout, moves the main account only. Move the money into it with the owner's key:

```
spl-token accounts <mint> --owner <wallet address> -v
spl-token transfer --from <account> --owner <wallet keypair> --fee-payer <your keypair> <mint> <amount> <wallet address>
```

**A gap below a sweep in an EVM customer address's nonces.** Fiatless fills only the treasury's. Send that address's own
transaction at the empty nonce. Is it a failed send to an address the merchant named? Never send that one, since that
address could be paid twice: send 0 to the customer's address itself at that nonce
([PayoutOffChain](payouts.md#payoutoffchain)).
