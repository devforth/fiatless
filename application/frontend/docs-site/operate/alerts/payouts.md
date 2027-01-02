---
title: "Payouts"
external: [txpool_content]
---

# Payouts

Payouts that do not go out, land or settle, the treasury cases behind them, and payout approval.

## WithdrawalsNotLeavingTheQueue {#withdrawalsnotleavingthequeue}

Payouts have waited unsent for 30 minutes, and customers notice. An alert that names a network is one of two cases:

- with `kind="payout"`, payouts there wait because their fee is over your limit:
  [PayoutsOverTheFeeLimit](#payoutsoverthefeelimit);
- with no `kind`, queued sweeps there cannot pay their fees:
  [SweepsWaitingForNativeFunds](sweeps.md#sweepswaitingfornativefunds).

For the rest, see what each payout waits for:

```sql
SELECT id, blockchain_id, created_at, attempt_count, last_error, last_error_at
  FROM withdrawals WHERE kind = 'payout' AND status = 'queued' ORDER BY created_at;
```

The console's **Payouts** page says why each one waits. A waiting payout spends no attempt and goes out by itself once the
cause ends.

| `last_error`, or what the page says | What to do |
|---|---|
| **Sends are on hold** | Someone switched **Hold sends** on. Switch it off ([Holding payout sends](../run/backups-and-recovery.md#holding-payout-sends-for-a-planned-backup)) |
| `treasury_funds_insufficient`, `treasury_rent_exempt_minimum_insufficient`, or the page names the treasury | Send the treasury the coin and press **Count** for it on Home. If deposits hold it, see [DepositsNotSwept](sweeps.md#depositsnotswept) |
| The same, and payments wait for the merchant's answer | Their money does not reach the treasury. [List them](#payments-that-wait), and have the merchant release those it accepts |
| `network_fee_above_limit` | [PayoutsOverTheFeeLimit](#payoutsoverthefeelimit) |
| `treasury_nonce_drift` | [TreasuryNonceDrift](#treasurynoncedrift) |
| `canonical_checkpoint_unavailable` | The scanner is behind: [ScannerBehindHead](scanners.md#scannerbehindhead) |
| `rpc_estimate_refused` | On EVM: the transfer would fail, or it needs more gas than **Fee limits** allow. If the gas there is too low, raise it. This one does spend attempts: after ten the payout fails and its amount comes back |
| `rpc_estimate_failed`, `reference_block_unavailable`, `blockhash_unavailable`, `destination_token_account_unknown`, `node_not_ready` | The node does not answer, or refuses for now. Fix or replace it |
| `validated_ledger_unchanged` | The XRPL node's ledger does not move. Use another node |
| `fee_below_node_floor` | The network's fee is above what the payout pays. On XRPL raise `XRPL_OUTBOUND_FEE_DROPS`; on Bitcoin wait, or raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` |
| `signing_interrupted` | The database is too slow for the lane. Relieve it |
| `needs_operator` | [End it](#stuck-payout), or remove what holds it: a set-aside payout goes on with **Return** on Home, one whose coin is off once its **Payouts** switch is on. If a transfer that looks like it paid something else, **Send anyway**. If its page names an earlier payout that may still arrive, see [what ends that wait](#repeat-waits) |
| Nothing | The payout lane does not run or fails: [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle). On EVM a sent payout or gas top-up that does not land also holds the ones behind it: [PayoutNotOnChain](#payoutnotonchain) |

After you change a setting, [recreate the `api`](../install/configuration.md#apply-a-change).

### Payments that wait for the merchant's answer {#payments-that-wait}

With `HOLD_PAYMENTS` on, a payment stays at the customer's address until the merchant answers with its id
([Held payments](../../held-payments.md)). The console lists them under **Held payments**, where you can answer for the
merchant ([HeldPaymentsWaiting](deposits.md#heldpaymentswaiting)). Turning the setting off frees none of these:

```sql
-- The payments that wait for the merchant's answer
SELECT hold.id, asset.blockchain_id, asset.asset_key, hold.amount, now() - hold.created_at AS age
  FROM payment_holds AS hold
  JOIN chain_assets AS asset ON asset.id = hold.chain_asset_id
  JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
 WHERE hold.status = 'waiting' AND payment.state <> 'reverted'
 ORDER BY hold.created_at;
```

### A stuck payout {#stuck-payout}

Open the payout. Both buttons are in **Details** and need `custom:withdrawals.end`. Look on an explorer that is not your
node: did a transaction from the treasury pay it?

- **Yes.** Press **This transaction paid it** and paste its hash. Fiatless checks it on chain and confirms the payout.
- **No, the treasury did not pay it.** Press **It was not paid**. The payout fails, its amount and fee are available
  again, and the merchant gets `payout.failed`.
- **It was paid from a wallet that is not the treasury.** Fiatless never sees such a payment. Tell the merchant first that
  it was paid, so nobody pays it again, then press **It was not paid**.
- **"It may still land."** Wait. Fiatless signed a transaction that the network can still include. If it lands, the payout
  ends by itself. If it no longer can, press the button again.

Nothing is sent by either button. If a transfer already looks like this payout, **It was not paid** shows its hash: tick it
only when you know it paid something else. [Rare cases](#rare-cases) has the other refusals.

### A payout that failed by itself {#failed-payouts}

These failed unsigned and cost nothing. Fix the cause and have the merchant create a new payout.

| Code | Cause |
|---|---|
| `token_refuses_the_treasury` | The coin's issuer froze the treasury or paused the coin. "Ready to pay out" reads 0 for it, and its sweeps wait. Settle it with the issuer |
| `token_refuses_the_transfer` | The coin refuses this destination or amount |
| `node_refuses_the_transfer` | The network would refuse it. The log says why: "the node refuses a payout; it fails unsigned" |
| `destination_account_below_reserve`, `destination_account_not_found`, `destination_tag_required`, `destination_refuses_the_sender`, `destination_is_the_treasury` | The XRPL destination cannot take it. The merchant changes the payout |
| `amount_below_dust_limit` | Too small for Bitcoin |

### Check the ledger's balances {#check-ledger-balances}

If a payout that the ledger covers fails with `insufficient_balance`, or [KeptTotalDrifted](ledger.md#kepttotaldrifted)
names `ledger_account_balances`:

1. List each account whose kept balance differs from its postings. A row is a defect: save it and report it.

    ```sql
    -- Ledger accounts whose posted total is not the sum of their postings
    SELECT account.id, account.blockchain_id, account.chain_asset_id,
           COALESCE(balance.posted, 0) AS posted_total, COALESCE(posted.total, 0) AS postings
      FROM ledger_accounts AS account
      LEFT JOIN ledger_account_balances AS balance ON balance.ledger_account_id = account.id
     CROSS JOIN LATERAL (
           SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END) AS total
             FROM ledger_postings AS posting
            WHERE posting.ledger_account_id = account.id) AS posted
     WHERE COALESCE(balance.posted, 0) <> COALESCE(posted.total, 0);
    ```

2. Set them back, as the schema owner. This holds every posting until it commits.

    ```sql
    BEGIN;
    LOCK TABLE public.ledger_postings IN SHARE ROW EXCLUSIVE MODE;
    INSERT INTO public.ledger_account_balances AS balance (ledger_account_id, posted)
    SELECT account.id, COALESCE((
               SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
                 FROM public.ledger_postings AS posting
                WHERE posting.ledger_account_id = account.id), 0)
      FROM public.ledger_accounts AS account
        ON CONFLICT (ledger_account_id) DO UPDATE SET posted = EXCLUDED.posted;
    COMMIT;
    ```

## PayoutsOverTheFeeLimit {#payoutsoverthefeelimit}

The network's fee today is above what you let a payout pay, so it waits unsigned as `network_fee_above_limit`. Nothing is
spent. It goes out by itself once the fee falls. Payouts of other coins go on.

- **Tron.** The log names the limit it needs as `fee_limit_sun`. To send now, raise `TRON_OUTBOUND_FEE_LIMIT_SUN` to at
  least that, and [recreate the `api`](../install/configuration.md#apply-a-change). Every payout then holds the
  larger fee in TRX, so the treasury needs that much.
- **Bitcoin.** The node's estimate is above `BITCOIN_OUTBOUND_MAX_FEE_RATE`. Raise it to at least the logged estimate and
  [recreate the `api`](../install/configuration.md#apply-a-change), but only on a node you trust: this limit is
  what stops a node that inflates its estimate. On a test network set `BITCOIN_OUTBOUND_CONFIRMATION_TARGET` to `144` instead.
- **EVM.** The gas price or the whole fee is above **Fee limits**, under **Details** on the network's page. To send now,
  raise them there and [recreate the `api`](../install/configuration.md#apply-a-change). The payout shows this reason
  until its next try, and newer payouts may go before it for about 10 minutes. When about 50 payouts wait like this, the
  gas for token sweeps waits too, on every EVM network.

If the payout is not worth waiting for, [end it as not paid](#stuck-payout).

## PayoutNotOnChain {#payoutnotonchain}

A payout was sent over an hour ago and is in no block. This lists sent sweeps and gas top-ups too; the same steps apply to
them.

```sql
SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.kind, withdrawal.status, withdrawal.tx_hash,
       withdrawal.broadcast_at, withdrawal.last_error
  FROM withdrawals AS withdrawal
 WHERE withdrawal.status IN ('broadcast', 'confirming')
   AND NOT EXISTS (
       SELECT 1 FROM chain_transactions AS landed
        WHERE landed.blockchain_id = withdrawal.blockchain_id AND landed.tx_hash = withdrawal.tx_hash
          AND landed.inclusion_position IS NOT NULL)
   AND NOT EXISTS (
       SELECT 1
         FROM signed_transaction_intents AS intent
         JOIN chain_transactions AS landed
           ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
        WHERE intent.withdrawal_id = withdrawal.id AND landed.inclusion_position IS NOT NULL)
 ORDER BY withdrawal.broadcast_at;
```

**On EVM** the gateway sends the same bytes again every cycle. The log says why the node refuses them: "the node refused an
evicted EVM withdrawal's bytes". For `insufficient funds`, fund the treasury. If the base fee is above the payout's cap,
wait for it to fall. If the treasury's nonce on chain is below the payout's and nothing fills the gap, press **Fill empty
nonce** in **Details** on the payout's page (`custom:withdrawals.end`). It shows on a stuck payout when Fiatless signed
nothing at the nonce below, also on a queued payout that waits behind a sent payout or gas top-up.

The gateway sends an empty transfer from the treasury to itself at that nonce, and the payout lands behind it. The fill's
fee shows as an `outside_outflow` incident: acknowledge it as such. The page says what the fill did. If a transaction
already took the nonce, the gap is gone. If a lower nonce is empty too, fill that one first.

**On Tron, Solana and XRPL** a sent payout expires. The lane then proves it absent and sends it again, or fails it. One
that stays here waits for that proof: is the scanner behind or halted ([Scanners](scanners.md)), or the payout lane
failing?

**On Bitcoin** ask the node for the transaction (`bitcoin-cli getmempoolentry <txid>`). If the node dropped it, send it
again with the raw bytes from [this query](#bitcoin-raw). Every version spends the same coins, so it pays once.

## OutboundReconciliationNeedsAnOperator {#outboundreconciliationneedsanoperator}

The gateway cannot tell by itself what became of a sent payout, sweep or gas top-up, so it waits for you. Or, where the
alert names a network, a reorg took a finished one out of the chain: [PayoutOffChain](#payoutoffchain). Its money stays
held, and nothing is sent twice. **Open payout** beside the case in **Cases** leads to its page: [end it
there](#stuck-payout), and the case closes with it. A sweep or a gas top-up has no page: end it with **It was not paid**
beside its case. A gas top-up that can land no more holds every payout of its network until you do.

```sql
SELECT id, blockchain_id, withdrawal_id, attention_reason_code, last_safe_error_code, created_at
  FROM outbound_reconciliation_cases WHERE status = 'operator_attention' ORDER BY created_at;
```

First look the transaction up on an explorer that is not your node. If a block holds it, the gateway adopts it by itself
once the scanner reads that block.

| `attention_reason_code` | What to do |
|---|---|
| `reconciliation_attempts_exhausted` | The node answers and keeps refusing the bytes. `last_safe_error_code` says on what. Remove the reason; the same bytes go out again |
| `max_fee_below_base_fee` | Wait for the fee to fall |
| `nonce_consumed_elsewhere` | Another transaction took its nonce: [end it](#stuck-payout), and see [whose it was](#nonce-taken) |
| `bitcoin_signed_attempts_exhausted` | Find out why the node refused it, then [send it yourself](#bitcoin-raw) |
| `bitcoin_signed_coins_spent_elsewhere` | Another transaction spent its coin: [end it](#stuck-payout), and see [whose it was](#coins-spent) |

Never have a payout paid again until it is `failed`: until then it can still land.

### Send a Bitcoin payout yourself {#bitcoin-raw}

This gives the dearest version it signed. Send it with `bitcoin-cli sendrawtransaction <raw> 0`; the gateway settles
whichever version lands.

```sql
SELECT version.txid, version.fee_rate_sat_per_vbyte,
       encode(signed.signed_transaction_bytes, 'hex') AS raw
  FROM bitcoin_transaction_intents AS version
  JOIN signed_transaction_intents AS signed
    ON signed.id = version.signed_transaction_intent_id
 WHERE version.withdrawal_id = '<withdrawal id>'
 ORDER BY version.fee_sat DESC
 LIMIT 1;
```

### PayoutOffChain {#payoutoffchain}

A reorg took a finished payout's transaction out of the chain, or the other transaction that had ended it. Normally there
is nothing to do: it lands again, and the alert clears. Meanwhile the payout keeps its status and the merchant sees no
change. **Count** and gap credits of that coin may wait until then (`payout_off_chain`).

Run this query as the schema owner. It only reads:

```sql
SELECT payout.id, payout.kind, network.name, network.network, payout.status, payout.tx_hash, allocation.nonce,
       settled.metadata ->> 'nonce' AS settled_at_nonce,
       CASE WHEN payout.payment_hold_id IS NOT NULL THEN payout.destination_address END AS named_by_the_merchant
  FROM withdrawals AS payout
  JOIN blockchains AS network ON network.id = payout.blockchain_id
  LEFT JOIN chain_transactions AS settled ON settled.id = payout.chain_transaction_id
  LEFT JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = payout.id
 WHERE payout.status IN ('confirmed', 'failed')
   AND (settled.state = 'reverted' AND (payout.status = 'confirmed' OR ended_payout_may_land(payout.id))
           AND NOT EXISTS ( -- its own transaction has paid since
                SELECT 1 FROM signed_transaction_intents AS own
                  JOIN chain_transactions AS landed
                    ON landed.blockchain_id = own.blockchain_id AND landed.tx_hash = own.tx_hash
                 WHERE own.withdrawal_id = payout.id AND landed.state <> 'reverted'
                   AND withdrawal_transaction_outcome(payout.id, landed.id) IS DISTINCT FROM FALSE)
        OR (allocation.status = 'replaced' OR payout.status = 'failed' AND EXISTS (
                SELECT 1 FROM bitcoin_transaction_intents WHERE withdrawal_id = payout.id))
           AND ended_payout_may_land(payout.id));
```

- **A payout on EVM or Bitcoin confirmed on its own transaction.** The gateway sends the same bytes again, so it pays
  once. If the node refuses them, the log says why: remove the reason.
- **A failed payout on EVM.** It is never sent again, and its empty nonce holds every later payout. Do not fill a nonce
  at which somebody paid a customer by hand, or where the button names a payment: if you confirmed a payout on that
  payment, take [these steps](#paid-by-reorged) for that payout, and if not, let the payment land first, unless
  something else has paid that debt since: then fill it, or that payment would pay a second time. Fill any other one at
  once, since the merchant's new payout for the same debt [waits for it](#repeat-waits): on the page of the payout with
  the next nonce ([PayoutNotOnChain](#payoutnotonchain)).
- **A payout on EVM confirmed on another transaction.** Tell the merchant to make no new payout for this debt. Look that
  transaction up on an explorer, and wait for it to land again. If the merchant has made one already, or this query
  still lists the payout an hour after the reorg, take [these steps](#paid-by-reorged) before you fill any nonce or send
  anything: other transactions can pay this debt too.
- **A payout on Bitcoin confirmed on another transaction.** Tell the merchant to make no new payout for this debt, and
  [end](#stuck-payout) any that waits (tick every transaction its page names, also the payment): it goes out once the
  payment is confirmed again. The gateway sends nothing for the first one. Look that transaction up on an explorer. If
  no block holds it, wait for it to land again, or send its raw bytes again. Do not pay again with another coin: both
  payments could arrive.
- **A failed payout on Bitcoin.** Its coin is free again, so it can still arrive, and a new payout for the same debt
  [waits](#repeat-waits-bitcoin).
- **A sweep or gas top-up.** Its address is swept again once it lands, or once it can land no more. Did a `confirmed` one
  pay [an address the merchant named](../../held-payments.md#send-the-money-to-an-address) (the query's last column)? Once
  it can land no more, its money goes to the treasury: tell the merchant, who pays that address with an ordinary payout.
- **A failed send to an address the merchant named, on EVM.** The gateway never sends it again, because the merchant was
  asked again. Do not send it by hand either: that address could be paid twice. Nothing at the customer's address moves
  until it lands by itself or another transaction takes its nonce. No button does that yet: with the customer address's
  own key, send 0 from the address to itself at that `nonce`. The failed send can then never pay.
- **A payout on Tron, Solana or XRPL.** Nothing sends it again, and its own transaction expires. Check your node first:
  this takes a failure of the network, or a node that lost its chain. If it was confirmed on another transaction, that one
  may still land: [tell the merchant what the chain shows](#paid-by-reorged).

**A payout confirmed on its own transaction that does not come back.** Look it up on an explorer that is not your node. If
a block holds it, it paid: replace your node. If none does, press **It was not paid** in **Details** on its page. The
money goes back to the ledger, and the merchant gets `payout.failed` and pays with a new payout. The button accepts this
on Tron once the transaction has expired, and on EVM once another transaction holds its nonce. On Bitcoin, Solana and
XRPL there is no button: escalate it to whoever owns the deployment's funds.

On Bitcoin another transaction may have spent the coin meanwhile: [Rare cases](#reorged-coin-spent).

## OutboundReconciliationNotResolving {#outboundreconciliationnotresolving}

A case has stayed open for an hour. The gateway still works on it, but something keeps it from finishing:

```sql
SELECT id, blockchain_id, withdrawal_id, last_safe_error_code, last_error_at, attempt_count
  FROM outbound_reconciliation_cases
 WHERE status IN ('pending', 'retry', 'running')
 ORDER BY created_at;
```

- `reconciliation_lookup_failed`, `reconciliation_nonce_lookup_failed`: the node does not answer. Fix or replace it.
- `reconciliation_max_fee_below_base_fee`: wait for the fee to fall.
- Nothing new since the case opened: no case is worked while the scanner is behind or halted ([Scanners](scanners.md)).

## TreasuryNonceDrift {#treasurynoncedrift}

The node knows a treasury transaction that the gateway did not send, or its count is wrong. The network's payouts and gas
top-ups wait, so that none is signed at a nonce something else takes. Nothing is spent.

```sql
SELECT blockchain_id, address, pending_nonce, next_nonce, observed_at
  FROM evm_treasury_nonce_drifts
 ORDER BY observed_at;
```

Look for the transaction on an explorer, or with `eth_getTransactionCount` at `latest` and `pending`, or
`txpool_content`.

- **You sent it.** Let it mine. The payouts go on by themselves once it is deep enough: about 26 minutes on Ethereum, a
  minute on BSC. To stop it, replace it from the treasury's key with an empty transfer to itself at the same nonce and a
  higher fee.
- **Nobody of yours sent it.** The treasury's key signed it: [a leaked seed](../incidents/compromise.md#seed).
- **There is none.** The provider answered wrongly, often one stale server behind a pool. Fix or replace it. The hold
  ends at the first cycle that reads the right count, and the replacement must answer `eth_getTransactionCount` at a
  block hash. "read the EVM treasury nonce at the confirmed block" in `last_error` is a node that cannot.

What the gateway has recorded about the treasury's nonces, newest first:

```sql
SELECT id, block_position, nonce, account_nonce, provider, retired_at
  FROM evm_nonce_consumption_proofs
 WHERE blockchain_id = '<network id>'
 ORDER BY block_position DESC
 LIMIT 20;
```

A row with `retired_at` counts no more: a lower count at a newer block showed it wrong. The log line "a lower EVM nonce
answer at a newer confirmed block" names that block, the count, the provider and the rows (`proof_ids`).

"the node refused an EVM transaction as nonce too low" in the log means that a transaction from outside took a nonce the
gateway had just signed at. Nothing was sent. The payout gets a case: [OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator).

## TreasuryOutflowNotByTheGateway {#treasuryoutflownotbythegateway}

Money left a treasury and the ledger did not expect it. The `kind` label says how:

- `outside_outflow`: a transaction the gateway did not make;
- `reserved_input_spent`: a Bitcoin coin held for a payout was spent by another transaction;
- `failed_payout_landed`: [a payout the gateway had failed, or confirmed on another transaction, was paid after
  all](#failedpayoutlanded).

For the first two, find the transaction with the query under
[TreasuryIncidentsUnacknowledged](#treasuryincidentsunacknowledged). Your own transfer or a nonce fill's fee is fine:
acknowledge it with what it was. One you cannot account for is [a leaked seed](../incidents/compromise.md#seed) until
shown otherwise: stop payouts and sweeps on that network and move what the treasury still holds.

### FailedPayoutLanded {#failedpayoutlanded}

The treasury paid a payout after Fiatless had given its money back, so the customer may be paid twice. That takes a reorg
deeper than the scanner follows, or a node that answered wrongly. The query shows the transaction that paid:

- **The payout is `failed`, and the transaction is its own.** The ledger still counts that money, and the merchant may
  have sent the payout again.
- **The payout is `failed`, and the transaction is a payment by hand.** You ended the payout with **It was not paid** after
  a reorg had taken that payment, and it landed after all. The ledger has charged it already, and the merchant may have
  sent the payout again.
- **The payout is `confirmed`.** You confirmed it on another transaction, and its own landed too. Look the other one up
  on an explorer. If it succeeded in a block, the customer was paid twice; if it failed there, once. If a reorg took it,
  they were paid once so far, but it can still land, and so can a new payout of the merchant. On EVM take [these
  steps](#paid-by-reorged) now. On Bitcoin wait until another transaction holds its coin.

```sql
SELECT incident.id, incident.blockchain_id, landed.tx_hash, payout.withdrawal_id,
       incident.amount, incident.detected_at
  FROM treasury_incidents AS incident
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
 CROSS JOIN LATERAL (
       SELECT withdrawal_id FROM signed_transaction_intents
        WHERE blockchain_id = landed.blockchain_id AND tx_hash = landed.tx_hash
       UNION
       SELECT id FROM withdrawals WHERE chain_transaction_id = landed.id AND status = 'failed'
          AND chain_asset_id = incident.chain_asset_id) AS payout
 WHERE incident.kind = 'failed_payout_landed' AND incident.acknowledged_at IS NULL;
```

Escalate it to whoever owns the deployment's funds, settle the amount with the merchant, then acknowledge the incident
with what was done. For a failed payout whose own transaction landed, **Count** of that treasury is refused until you
acknowledge it, and the next **Count** then takes the payment off the gap it adds; while the ledger counts more than the
treasury holds, no button corrects it.

## TreasuryIncidentsUnacknowledged {#treasuryincidentsunacknowledged}

The chain charged or delivered something other than the gateway planned. The books already follow the chain; a person
must look and acknowledge it on Home (**Needs attention**, permission `custom:treasury_incidents.acknowledge`).

```sql
SELECT incident.kind, network.name, network.network, landed.tx_hash, incident.amount, incident.detected_at,
       (SELECT string_agg(id::text, ', ') FROM withdrawals WHERE chain_transaction_id = landed.id) AS payouts
  FROM treasury_incidents AS incident
  JOIN blockchains AS network ON network.id = incident.blockchain_id
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
 WHERE incident.acknowledged_at IS NULL
 ORDER BY incident.detected_at;
```

| Kind | What it means |
|---|---|
| `fee_hold_overrun` | The network charged more than the fee held for it |
| `rent_hold_overrun` | A Solana account cost more rent than was held. If another node gives a higher `getMinimumBalanceForRentExemption` for 165 bytes, replace yours |
| `transfer_shortfall` | The coin delivered less than the treasury paid |
| `confirmed_payout_failed` | The transaction a payout was confirmed on landed again after a reorg, and failed. Press **It was not paid** on the page of every payout confirmed on it (the query's last column), then acknowledge. If something else has paid one since, first tell the merchant what paid it, and tick what its page names: here the tick is right even for the one that paid this debt. But if you had confirmed one on a payment by hand, and something else has paid it since or the button refuses, what the payout signed may still pay or has landed: take [these steps](#paid-by-reorged) instead |

## LaneItemSetAside {#laneitemsetaside}

One item failed the same way five times in a row, so its lane set it aside and went on with the others. Nothing moved: it
keeps its status and its money, and a restart does not bring it back. Where the alert names a network, the item is a
customer address whose key does not match: [DepositKeyDerivesAnotherAddress](sweeps.md#depositkeyderivesanotheraddress).

```sql
SELECT id, lane, item_id, chain_asset_id, blockchain_id, failure_code,
       consecutive_failures, first_failed_at, quarantined_at
  FROM lane_item_quarantine
 WHERE quarantined_at IS NOT NULL
 ORDER BY quarantined_at;
```

`item_id` is the payout, sweep or gas top-up (`payout`), the case (`reconciliation`), the customer address (`sweep_item`)
or the history job (`history`). `failure_code` names the step that failed. The lane's log has the rest.

Fix the cause, such as `withdrawal_not_admitted_for_signing`: the payout's coin is not enabled for withdrawals. Then press
**Return** beside the item on Home (`lane_items.return`). A payout that can never be paid you [end on its
page](#stuck-payout), and so one whose [settlement was refused](lanes.md#settlement-refused). A sweep or a gas top-up has
no page: **It was not paid** is beside it on Home, and its address is swept again by itself.

## PayoutsNearTheDailyLimit {#payoutsnearthedailylimit}

The payouts of the last 24 hours that left without approval passed 85% of the install's daily USD limit. Nothing is held
yet. Your volume grew, or someone sends with a leaked merchant key and stays just under the limits, which no other alert
shows.

Read which key asked for them, and to how many addresses they went:

```sql
SELECT requested_by, count(*), sum(usd_value) AS usd, count(DISTINCT destination_address) AS destinations,
       max(created_at) AS newest
  FROM withdrawals
 WHERE kind = 'payout' AND approval_reason IS NULL
   AND created_at > clock_timestamp() - interval '24 hours'
 GROUP BY 1 ORDER BY 3 DESC;
```

- **You expect them.** Raise the daily limit on the console's **Payout approval** page
  (`custom:payout_limits.configure`), or the payout that passes it waits for approval.
- **You do not, or you are not sure.** Switch that page to **All manual**: every new payout then waits for a person. Ask
  the merchant about these payouts, and [revoke the key](../incidents/compromise.md#api-key) if they are not theirs.

Each payout counts at the USD value it was created with. Sweeps and gas top-ups never count.

## ApprovedPayoutsFarOverTheDailyLimit {#approvedpayoutsfaroverthedailylimit}

Operators approved more than ten times the daily USD limit today (UTC). A [held payment](../../held-payments.md) a person
sent to an address counts too. Read who approved what:

```sql
-- Who approved what today
SELECT approved_by, count(*), sum(usd_value), min(approved_at), max(approved_at)
  FROM (SELECT approved_by, usd_value, approved_at FROM withdrawals WHERE kind = 'payout'
        UNION ALL
        SELECT approved_by, usd_value, answered_at FROM payment_holds
         WHERE destination_address IS NOT NULL AND approved_by IS NOT NULL) AS approval
 WHERE approved_at >= date_trunc('day', clock_timestamp(), 'UTC')
 GROUP BY 1;
```

The audit log has each approval with its reason (`withdrawal.approved`; for a held payment `held_payment.approve`, or
`held_payment.send` where the person named the address). If they are not what you expect, sign that account out on the console's **Users** page and reset its second factor before
anything else.

## OnePersonApprovesManyPayouts {#onepersonapprovesmanypayouts}

One console user approved five or more payouts in ten minutes, held payments sent to an address counted. That is a batch
your team agreed on, or an account someone else is using. Read the approvals as above and ask the person. An approval
cannot be taken back once its payout is sent.

## PayoutWaitsForApproval {#payoutwaitsforapproval}

A payout, or a [held payment](../../held-payments.md) the merchant sends to an address, has waited over an hour for
approval, and the merchant's customer waits with it. The console's menu shows which:

- **Payouts**, on **To approve**: read why it waits, and approve or reject it.
- **Held payments**, on **To approve**: **Approve…** sends the money to the address the merchant named. **Release** keeps
  it: the merchant accepts the payment after all, so ask the merchant first.

Many at once, from one merchant key (`requested_by`) or to new destinations, is what the limits are there to stop: a
leaked key. Reject the payouts, and leave the held payments as they are: nothing moves until a person answers. Switch the
**Payout approval** page to **All manual** and rotate that key ([Compromise](../incidents/compromise.md#api-key)).

## SecurityControlChanged {#securitycontrolchanged}

Someone changed a control that holds money back: the payout approval or its limits, a price source, a webhook endpoint, an
account or role, an AI client's access, or a confirmation or fee policy. The `action` label says which. Find the change in
the console's **Audit log** and check that a person you know made it. If nobody did, sign that account out on the
**Users** page, reset its second factor and put the control back.

## Rare cases {#rare-cases}

### When a button refuses {#button-refusals}

| It says | What to do |
|---|---|
| Fiatless has seen no confirmed transaction with this hash | Check the hash. A new transaction counts once it confirms. A payment from a wallet that is not the treasury is never seen here: tell the merchant first that it was paid, then end the payout as not paid |
| This transaction did not pay this payout | It must send exactly the payout's amount, from the treasury, to its address, and pay no other payout. If you paid by hand in another way, first tell the merchant that it was paid, so nobody pays it again, then end the payout as not paid |
| This is the payout's own transaction | Wait: the payout ends on it by itself |
| This payout's own transaction landed, but without the full amount | Look that hash up: paste it if it paid the payout, or press **It was not paid** |
| Fiatless may still pay this payout by itself | It is less than an hour old and not set aside. Wait |
| A transaction spent this payout's coins and paid it | Press **This transaction paid it** with that hash |
| A reorganisation took back the transaction that paid it | It, or one the payout signed, may still land or has landed: [what to do](#paid-by-reorged) |
| Something about a restored database | [Finish the recovery](../run/backups-and-recovery.md#recovering-after-a-restore) first |

### A payout that waits for an earlier one {#repeat-waits}

Its page says **An earlier payout may still arrive**. Most often that one failed, and a reorg took back what had ended it,
or, on Tron, Solana and XRPL, the scanner is behind or failing and cannot prove that it expired. This one has the same
amount and address, and if both arrived, the customer would be paid twice. So it waits, also when it is for a different
debt, and no button sends it. Once the earlier one can no longer arrive, it goes out by itself, or its page offers **Send
anyway**, or it fails if its attempts are spent. If the network's scanner halted, [clear the
halt](../incidents/halted-scanner.md) first: nothing ends the wait before that.

If the earlier payout is `confirmed`, someone paid it by hand, and a reorg took that payment or the payout's own
transaction. Then do this, not the steps below:

- **This one is for the same debt, on EVM.** It is the new payout in [these steps](#paid-by-reorged).
- **It is for the same debt, on another network.** Tell the merchant to make no other, and [end it](#stuck-payout) (tick
  every transaction its page names, also the payment), or it goes out as soon as the payment is confirmed again.
- **It is for a different debt.** Leave it, and follow [PayoutOffChain](#payoutoffchain) for the earlier one. Once that
  is settled, this one goes out by itself, or its page offers **Send anyway**.

If the earlier one is `failed`:

- **On Tron, Solana and XRPL** it ends by itself, usually within minutes.
- **On EVM** press **Fill empty nonce** in **Details** on its page. The button shows once a later payout is sent. If
  there is none, first make a small payout to a wallet of your own. After the fill it takes about 26 minutes on Ethereum.
  Do not pay the customer by hand instead: at another nonce the earlier one can still arrive, and at that nonce this
  payout goes out too while the treasury is not counted.
- **On Bitcoin** it may never end: [see below](#repeat-waits-bitcoin).

If the failed one arrives, the page says **Looks paid by** once it is confirmed, and the usual buttons are back. Press
**This transaction paid it** if it paid this debt, or **Send anyway** if this payout is for a different one. A reorg can
take back one that had already arrived, and the page says **Looks paid by** even when it can no longer arrive. Look the
hash up on an explorer. If no block holds it, it is a `failed` payout's own and the network's scanner is up to date,
**Send anyway** is right for this same debt. If it is a payment someone made by hand, wait: it can still arrive, and the
customer would be paid twice. On EVM, if a payout was confirmed on that payment and no block holds it, **Send anyway**
refuses until another transaction holds its nonce.

#### On Bitcoin {#repeat-waits-bitcoin}

A Bitcoin payout does not expire. It can arrive until another transaction spends its coin, and that may never happen. Wait,
or pay by hand **with that same coin**. With any other coin both can arrive, and the customer is paid twice. An earlier
payout of several coins can show here although one of them is already spent: the steps below end that wait too.

1. Find the earlier payout's coins by the hash on the page. Spending one of them is enough.

    ```sql
    -- The coins an earlier Bitcoin payout spends
    SELECT coin.txid, coin.vout, coin.amount_sat
      FROM bitcoin_transaction_intents AS version
      JOIN bitcoin_utxos AS coin ON coin.spent_by_reservation_id = version.reservation_id
     WHERE version.txid = '<hash>';
    ```

2. Pay the payout's exact amount to its address from the treasury, in a wallet that lets you choose the coin. Pay no
   payout of another amount or address in it: while the treasury is not counted, that one would go out too.
3. Once that transaction is confirmed, press **This transaction paid it** and paste its hash.

### Another transaction took its nonce (EVM) {#nonce-taken}

The treasury key signed something the gateway did not send. Unless you did it, treat it as [a leaked
seed](../incidents/compromise.md#seed). Both buttons say "It may still land" until the gateway has proof that the nonce is
taken, deep enough that no reorg returns it: about 26 minutes on Ethereum. A pool in which one server answers low keeps
withdrawing the proof (the log says "a lower EVM nonce answer at a newer confirmed block" and names it), so point the
network at one good node. Read the proof:

```sql
SELECT payout.status, payout.failure_code, allocation.nonce, intent.tx_hash,
       proof.block_position, proof.block_hash, proof.account_nonce, proof.observed_at
  FROM withdrawals AS payout
  LEFT JOIN evm_nonce_allocations AS allocation
    ON allocation.withdrawal_id = payout.id
  LEFT JOIN signed_transaction_intents AS intent
    ON intent.evm_nonce_allocation_id = allocation.id
  LEFT JOIN evm_nonce_consumption_proofs AS proof
    ON proof.blockchain_id = allocation.blockchain_id
   AND proof.address = lower(allocation.address)
   AND proof.nonce = allocation.nonce
   AND proof.retired_at IS NULL
   AND EXISTS (SELECT 1 FROM chain_blocks
                WHERE id = proof.block_id AND status = 'canonical')
 WHERE payout.id = '<withdrawal id>';
```

### Another transaction spent its coins (Bitcoin) {#coins-spent}

The other transaction's hash is the coin's `bitcoin_utxos.spent_by_txid`. If it paid the payout's address the amount, it is
this payout, changed on its way or made by hand: **This transaction paid it**. If not, treat it as [a leaked
seed](../incidents/compromise.md#seed) unless you did it, and press **It was not paid**. If a reorg takes that transaction
back first, the payout goes out again by itself. Then acknowledge the `reserved_input_spent` incident.

### A payout you confirmed, and a reorg took the transaction {#paid-by-reorged}

You pressed **This transaction paid it**, and a deep reorg took that transaction: below it is called the payment. The
ledger gives the money back, and charges it again when the payment lands again. Most often that happens by itself, and the
alert clears. Until then the payout stays `confirmed`. Do not pay the customer again by hand.

**On EVM, if the treasury's address sent the payment**, take these steps when an hour after the reorg [the
query](#payoutoffchain) still lists the payout, or at once if an incident sends you here or the merchant has made a new
payout for this debt. Up to three transactions can still pay this one debt: the payment, the payout's own, and that new
payout. If the alert names several such payouts, take them through the steps together. Send nothing and fill no nonce
before step 3.

1. Switch **Hold sends** on, on the console's **Payouts** page (`custom:payouts.hold`). It holds the payouts of every
   network until step 7. Tell the merchant to make no new payout for this debt.
2. Find the transactions and their nonces. One with no `tx_hash` was never sent:

    ```sql
    -- What can pay the debt: give the ids of the payout and of each new one
    SELECT payout.id, signed.tx_hash, allocation.nonce::numeric AS nonce
      FROM withdrawals AS payout
      LEFT JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = payout.id
      LEFT JOIN signed_transaction_intents AS signed ON signed.evm_nonce_allocation_id = allocation.id
     WHERE payout.id IN ('<withdrawal id>', '<new withdrawal id>')
    UNION
    SELECT payout.id, settled.tx_hash, (settled.metadata ->> 'nonce')::numeric
      FROM withdrawals AS payout
      JOIN chain_transactions AS settled ON settled.id = payout.chain_transaction_id
     WHERE payout.id IN ('<withdrawal id>', '<new withdrawal id>')
     ORDER BY nonce DESC NULLS LAST;
    ```

    Look each one up on an explorer that is not your node, and everything else the treasury sent since the payment:
    somebody may have paid this debt by hand once more. Ask whoever holds the treasury's key what else they signed for
    it, since an explorer may not show a transaction that waits above an empty nonce.
3. Stop each one that can pay this debt and that no block holds, **the highest nonce first**: once a nonce is taken,
   what waits above it goes out. To stop one, whoever holds the treasury's key sends 0 from the treasury to itself at
   its nonce, through the gateway's node, with the maximum fee and the priority fee each at least a tenth above what it
   had, and above today's. Send nothing at a nonce that a transaction in a block holds.
4. If a nonce below them is empty, send 0 there the same way. If somebody had paid another debt by hand at it and
   nothing else has paid that debt, send that payment again instead.
5. Wait until a block holds each of these nonces, and then until no reorg the scanner follows can undo that: about 26
   minutes on Ethereum, longer while `EVM_MAX_REORG_DEPTH` is raised. Look them all up again, and what else the treasury
   sent since: one may have landed before you could stop it.
6. End what did not pay, with **It was not paid** in **Details** on its page. The merchant gets `payout.failed`, so
   first tell them what paid, or what will. A payout that was never sent can be ended once it is an hour old. On a new
   payout's page tick every transaction it names: here the tick is right even for the one that paid this debt. A queued
   payout of this amount to this address is a new payout too, unless the merchant names another debt for it.
   - **One of them, or another payment by hand, paid.** End every new payout that did not pay, and the first one only if
     a new one paid.
   - **None paid.** End the first payout (tick what its page names once you know that it did not pay this debt) and
     every new one that was sent. Of those never sent, leave one, which pays now, and end the rest. If there is none,
     tell the merchant to make a new payout.
   - **Two paid.** The customer was paid twice: end every new payout that did not pay, and settle it with the merchant.
7. Once no payout of this debt waits except the one that pays now, switch **Hold sends** off. If that one's page says
   **Looks paid by** the payment, press **Send anyway**.

**If another payment by hand paid the debt, leave the first payout `confirmed`:** the button would end it, and the
merchant would pay again. If the first payout is to end, and its own transaction had landed and failed, or the payment
landed again and succeeded without paying it, the button can be missing or refuse, whatever it says: then tell the
merchant that it paid nothing.

**On another network, or if another wallet sent the payment**, tell the merchant to make no new payout for this debt,
[end](#stuck-payout) any that waits (tick every transaction its page names, also the payment), and wait. Look the
payment up on an explorer and tell the merchant what the chain shows. No button ends the first payout. On EVM its own
transaction can pay as well while its nonce is empty, and so can a new payout that was already sent: stop both as in
steps 3 to 5, the highest nonce first, then end the new one. Fill no nonce before that: it would send the new payout.

Where the alert stays on for good, silence it for that network and run [its query](#payoutoffchain) regularly, since a new
case there no longer pages.

### A reorg took a confirmed Bitcoin payout, and another transaction spent its coin {#reorged-coin-spent}

It takes a reorg deeper than the confirmation count, and then a transaction the gateway did not send. The payout can no
longer land, but it stays `confirmed` and charged beside the other transaction. So the ledger holds less BTC than the
chain, by the payout's amount and fee, and **Count** of BTC stays closed (`payout_off_chain`). No command ends this, and
nothing is overspent.

Unless you made that transaction, treat it as [a leaked seed](../incidents/compromise.md#seed). Look up on an explorer
whether it paid the payout's destination, since the merchant still reads the payout as paid. Then acknowledge the
`reserved_input_spent` incident.

The spent coin can also be the change of the gateway's own earlier payout, and then no key leaked: the reorg swapped one
version of that payout for another, and the first one's change is gone. No incident is raised, and the node refuses the
later payout for good. One that had not confirmed yet stays `broadcast` ([PayoutNotOnChain](#payoutnotonchain)).

A consolidation can lose a deposit's coin the same way. One that had not confirmed yet never ends, so no other run opens:
[BitcoinConsolidationStalled](sweeps.md#bitcoinconsolidationstalled) or
[BitcoinConsolidationNotConfirming](sweeps.md#bitcoinconsolidationnotconfirming) fires. For a confirmed one no alert
fires, and only the log says, each cycle, that the node refused it. No command ends either: escalate it to whoever owns
the deployment's funds.
