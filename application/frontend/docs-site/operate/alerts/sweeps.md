---
title: "Sweeps"
---

# Sweeps

Deposits that are not swept into the treasury, and the Bitcoin consolidation runs.

## DepositsNotSwept {#depositsnotswept}

A confirmed deposit of an asset with a sweep policy has waited six hours, and
no sweep of its wallet and asset created since it confirmed has confirmed, nor
has the planner since found the wallet empty or below its minimum. A sweep the
chain included and failed moved nothing, so it does not count.
`fiatless_deposit_unswept_seconds{network_id, asset_id, auto_sweep}` is the age
of the oldest such deposit since its transaction confirmed. The money is in
custody, but payouts spend the treasury only, so deposits that never reach it
starve them later. A network whose **Auto sweep** a person turned off reads
`auto_sweep="off"` and does not alert: it sweeps nothing on purpose, and the
gauge still shows its age. An asset whose sweep policy is switched off owes no
sweep at all.

The gauge reads deposits from the last 7 days only: an older one drops out, so
an alert that clears after a week with no new deposit is not resolved.

The deposits no sweep has handled are kept in `unswept_deposit_credits` by the
statements that write the credits, their transactions, the sweeps and the
policies, so the gauge reads each asset's oldest by index, not the week's
deposits. A deposit is handled by a sweep of its wallet and asset that
confirmed and was created after it confirmed, or by the planner's later
answer that the wallet was empty or below its minimum.
Bitcoin's coins, below, are still read from the week's history. The
scrape does not wait for that read: each replica reads beside the scrape, at
most every 30 seconds and for at most 2 minutes, and a scrape serves the newest
read with its ages carried forward. Only a replica's first scrape waits for its
first read. Once no read has finished for 10 minutes, every scrape of that
replica fails, so [FiatlessScrapeFailing](readiness.md#fiatlessscrapefailing) or [FiatlessTargetDown](readiness.md#fiatlesstargetdown) pages, and
the replica's log names why: `the unswept deposits read failed`, with the
database's error (a read cut at its 2 minutes by a storm of Bitcoin deposit
coins, or a refused query).

A deposit the gauge ages that a sweep has already settled, or one it does not
age though nothing swept it, means the kept list parted from the history (a
table whose triggers were disabled, or a restore of only some tables). This
lists the credits the history owes that the list misses, and those the list
holds that the history does not owe; both are empty:

```sql
-- Deposit credits the kept list and the history disagree on
WITH owed AS (
    SELECT credit.id
      FROM public.chain_effects AS credit
      JOIN public.chain_sweep_policies AS policy ON policy.chain_asset_id = credit.chain_asset_id
      JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = credit.wallet_id
      JOIN public.chain_events AS event ON event.id = credit.event_id AND event.blockchain_id = credit.blockchain_id
      JOIN public.chain_transactions AS chain_tx ON chain_tx.id = event.chain_transaction_id
     WHERE credit.created_at > now() - interval '7 days'
       AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND NOT EXISTS (
           SELECT 1 FROM public.withdrawals AS sweep
            WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
              AND sweep.kind = 'sweep' AND sweep.status = 'confirmed' AND sweep.created_at > chain_tx.confirmed_at)
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold')
              AND verdict.decided_at > chain_tx.confirmed_at)
), kept AS (
    SELECT chain_effect_id AS id FROM public.unswept_deposit_credits
     WHERE credited_at > now() - interval '7 days'
)
SELECT 'missed' AS kind, id FROM (SELECT id FROM owed EXCEPT SELECT id FROM kept) AS missed
UNION ALL
SELECT 'extra', id FROM (SELECT id FROM kept EXCEPT SELECT id FROM owed) AS extra;
```

A row is a defect: save the output and report it. Then set the week's credits
again as the schema owner, which holds credit, transaction and sweep writes
until it commits:

```sql
BEGIN;
LOCK TABLE public.chain_transactions, public.chain_events, public.chain_effects, public.deposit_wallets,
           public.chain_sweep_policies, public.withdrawals, public.sweep_verdicts
    IN SHARE ROW EXCLUSIVE MODE;
ALTER TABLE public.unswept_deposit_credits DISABLE TRIGGER unswept_deposit_credits_follow_credits;
SELECT public.refresh_unswept_deposit_credits(ARRAY(
    SELECT credit.id FROM public.chain_effects AS credit
     WHERE credit.created_at > now() - interval '7 days' AND credit.wallet_id IS NOT NULL
       AND credit.kind = 'balance_delta' AND credit.amount > 0
    UNION
    SELECT chain_effect_id FROM public.unswept_deposit_credits));
ALTER TABLE public.unswept_deposit_credits ENABLE TRIGGER unswept_deposit_credits_follow_credits;
COMMIT;
```

An `extra` credit can also come from a sweep's planning that ran while that
credit's confirmation was still being written: the planning could not see the
deposit, so its verdict does not cover it, and the next verdict on that wallet
clears it. Only one that outlives the wallet's next sweep is a defect.

Bitcoin has no sweep policies. There a deposit is a coin, owed once the
network's consolidation lane has opened a run, while it is `available` at a
deposit address, from its transaction's confirmation. A run begun after the
coin arrived that signed fewer than its 200-input limit left it out on purpose:
not worth its own input fee at the run's rate, a wallet whose history has not
completed, or a coinbase still maturing. A full run vouches for nothing, so
deposits arriving faster than consolidation drains them (about 2,400 to 4,100
a day at 6 confirmations, see [BitcoinConsolidationStalled](#bitcoinconsolidationstalled)) page here, as
does a lane that was switched off or stopped signing. The coins it counts,
oldest first:

```sql
-- The Bitcoin deposit coins no consolidation took
SELECT coin.txid, coin.vout, coin.address, coin.amount_sat, creator.confirmed_at, coin.created_at AS ingested_at
  FROM bitcoin_utxos AS coin
 CROSS JOIN LATERAL (
     SELECT confirmed_at, state FROM chain_transactions WHERE id = coin.chain_transaction_id OFFSET 0) AS creator
 WHERE coin.blockchain_id = '<network id>' AND coin.status = 'available' AND creator.state = 'confirmed'
   AND coin.created_at > now() - interval '7 days'
   AND EXISTS (SELECT 1 FROM deposit_wallets AS deposit
                WHERE deposit.address = coin.address AND deposit.blockchain_id = coin.blockchain_id)
 ORDER BY creator.confirmed_at
 LIMIT 50;
```

Read the newest runs with the query under [BitcoinConsolidationStalled](#bitcoinconsolidationstalled): runs
that each take 200 coins mean the backlog outgrows the lane; none recently
means the network's **Auto sweep** is off or the lane fails (`task_health` for
`canonical-bitcoin-sweep-*`).

On EVM, Tron, Solana and XRPL, this names each deposit not swept with its
wallet's newest sweep of the asset and the planner's verdict:

```sql
-- The newest sweep and planner verdict behind each deposit not swept
SELECT deposit.id AS deposit_wallet_id, deposit.address, deposit.history_sync_status,
       credit.chain_asset_id, credit.confirmed_at,
       (SELECT sweep.status || coalesce(' ' || coalesce(sweep.failure_code, sweep.last_error), '')
          FROM withdrawals AS sweep
         WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
           AND sweep.kind = 'sweep'
         ORDER BY sweep.created_at DESC LIMIT 1) AS newest_sweep,
       (SELECT verdict.verdict || ' at ' || verdict.decided_at
          FROM sweep_verdicts AS verdict
         WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id)
           AS newest_verdict
  FROM unswept_deposit_credits AS credit
  JOIN deposit_wallets AS deposit ON deposit.id = credit.deposit_wallet_id
 WHERE deposit.blockchain_id = '<network id>'
 ORDER BY credit.confirmed_at
 LIMIT 50;
```

A sweep is a `withdrawals` row of kind `sweep` from the deposit address to the
treasury, carried by its network's payout lane (the `-sweep-withdrawal-` tasks
in `task_health`); one that needs gas comes behind a `gas_top_up` row from the
treasury. The planner (`canonical-<family>-sweep-planner`) writes them, or a
verdict in `sweep_verdicts` when it queues nothing. Causes, cheapest first:

1. `history_sync_status` is not `completed`: the planner enrols no wallet before
   its history does ([WalletHistoryNeverCompletes](history.md#wallethistorynevercompletes)), and one whose address was
   used before Fiatless is never swept by itself ([UsedBeforeFiatless](history.md#usedbeforefiatless)).
2. Nothing plans the network: its **Auto sweep** is off on the network page, the
   asset has no sweep policy (the built-in assets get a default one; the
   network page sets another, and the next pass reads it with no restart), or
   no planner runs: its `-sweep-planner` task is missing from
   `task_health`, and `/readyz`, read with an `admin:metrics` key, names the
   network after `sweeping nothing on these networks` with why (the network
   page says it too). A network with an
   Auto sweep interval is planned at most that often.
3. The planner looked and queued nothing. **Sweep now** on the network page
   (`POST /api/v1/sweeps/sessions`) runs a pass past the switch and the
   interval, never past the fresh-address rule, and answers what it queued and,
   per wallet asset, why the rest queued nothing: `below_minimum`,
   `used_before_fiatless`, `not_checked_yet` (history not completed),
   `in_flight` (a sweep of the address is live), `set_aside`
   ([DepositKeyDerivesAnotherAddress](#depositkeyderivesanotheraddress), or a row under [LaneItemSetAside](payouts.md#laneitemsetaside)),
   `token_refused` (the token refuses that address's own transfer, as an
   issuer's freeze does: item 11), `treasury_refuses` (item 6, on XRPL item 4's
   treasury flags, or on Solana the treasury's own token account: item 11),
   `fee_above_cap` (on Tron, a token sweep's fee limit past
   `TRON_OUTBOUND_FEE_LIMIT_SUN`), `fee_payer_short` (item 7), or `waiting`: the
   node, the scanner (logged as `sweep planning waits for the scanner; the next
   pass plans`), the ledger's native funds (it queues nothing it cannot hold
   the fees of, see [SweepsWaitingForNativeFunds](#sweepswaitingfornativefunds)) or a failed sweep's quiet
   period. A wallet found empty or below its minimum is read again once its
   balance can have moved, or after as long as it had been still (an hour at
   least, a week at most); any other verdict, and a failed sweep, holds its
   wallet one quiet period, an hour.
4. The newest sweep is `queued` and waits, spending no attempt; `last_error`
   names why, as the console's network page does. A token sweep waits for its
   gas top-up to confirm: the top-up is the treasury's withdrawal to the
   address (on EVM a due payout goes before it), at most 8 are live per
   network, and one whose address already holds the gas ends unsent as
   `gas_already_there`. A Tron or EVM top-up the treasury cannot fund records
   nothing on its row: the network page says `treasury_funds_insufficient`
   from what its lane last read of the treasury
   ([WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), item 2). `network_fee_above_limit`: a token sweep waits a fee
   spike out. On EVM `deposit_nonce_unproven` (item 8). On Solana
   `treasury_rent_exempt_minimum_insufficient` (item 7),
   `treasury_token_account_unusable` (the treasury's token account for the mint
   is frozen or not the treasury's) or `node_not_ready`. On XRPL
   `insufficient_balance` (the ledger's XRP cannot hold the fee),
   `fee_below_node_floor`, `treasury_requires_destination_tag` (clear
   RequireDest on the treasury: an AccountSet with `ClearFlag` 1),
   `treasury_requires_deposit_authorization` (DepositAuth: `ClearFlag` 9) or
   `treasury_account_unfunded` (send the treasury at least the base reserve, 1
   XRP on mainnet, from outside; a sweep of that much or more creates it).
5. The newest sweep `failed`, and the planner plans its wallet again after the
   quiet period. `failure_code`: `sweep_stale` (the address no longer holds the
   amount and fee the planner fixed, or the fee rose past its ceiling; nothing
   was signed or charged), `sweep_not_admitted` (since the planner queued it,
   the asset's sweep policy was removed, its sweeping was switched off, or the
   network's treasury was bound to another address; nothing was signed or
   charged, and the log says "a sweep that no longer loads ended unsigned and
   uncharged". Nothing to do: the next pass plans the wallet under the current
   policy and treasury, or not at all while the policy is gone or **Auto sweep**
   is off; a row that keeps coming back for one wallet is a defect to report),
   `token_refused` or `token_refuses_the_transfer` (the
   token refuses that address's own transfer, such as the issuer's blacklist:
   settle it with the issuer and the merchant), `token_refuses_the_treasury`
   (item 6), `source_refuses_the_sweep` (a Solana node would refuse it: such
   as a few lamports that arrived after the sweep was planned and would stay
   behind below the rent-exempt minimum; nothing was signed or charged, and the
   next plan moves them too),
   `deposit_key_mismatch` ([DepositKeyDerivesAnotherAddress](#depositkeyderivesanotheraddress)), or
   `attempts_exhausted` (on XRPL after `deposit_account_not_found`: the node
   shows no deposit account). One the chain included and failed charged its fee
   and moved nothing.
6. A token refuses the treasury's own transfer: a pause, or the issuer's
   freeze of the treasury. Before it plans a token's wallets, the planner asks
   the token for the treasury's transfer of nothing to itself and, if it
   refuses that, of 1 unit, since some tokens refuse any transfer of nothing.
   While it refuses both, none of the token's wallets is planned, charged or set
   aside, the log says "a token's sweeps wait: it refuses the treasury's own
   transfer" at WARN, its payouts fail as `token_refuses_the_treasury`
   ([WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), item 7), and "Ready to pay out" reads 0
   for it. Per token the launch checklist lists:

   | Token | What refuses the treasury | Its answer |
   |---|---|---|
   | Ethereum USDT | Tether's blacklist of the treasury (`isBlackListed`) or `pause()` | `execution reverted`, no reason |
   | Ethereum USDC | Circle's blacklist of the treasury (`isBlacklisted`) or `pause()` | `execution reverted: Blacklistable: account is blacklisted`, or `…: Pausable: paused` |
   | Tron USDT | Tether's blacklist (`getBlackListStatus`) or `pause()` | `REVERT opcode executed` |
   | BSC USDT, BSC USDC | neither control today; BSC USDC is upgradeable, so one can arrive | none |

   Settle it with the issuer. The first pass whose probe passes deletes the row
   it read and logs "the token accepts the treasury's own transfer again: its
   sweeps resume" at INFO. A probe the node does not answer holds the token's
   sweeps the same way, uncharged, logged as "a token's sweeps wait: the node did
   not answer the treasury's probe". If the issuer will not lift it, remove the
   token's sweep policy on the network page and settle the deposits
   with the issuer and the merchants.

   ```sql
   SELECT refusal.blockchain_id, asset.asset_key, refusal.refused_at
     FROM treasury_transfer_refusals AS refusal
     JOIN chain_assets AS asset ON asset.id = refusal.chain_asset_id
    WHERE asset.standard IN ('evm_erc20', 'tron_trc20');
   ```
7. On Solana the treasury pays every sweep's fee. While it cannot pay one more
   above its rent-exempt minimum as the node answers it (0.0003296 SOL on
   mainnet and devnet on 2026-12-16) beside what payouts and sweeps
   in flight hold, the planner answers `fee_payer_short` and logs "an asset's
   sweeps wait: the treasury, every sweep's fee payer, cannot pay one more above
   its rent-exempt minimum" at WARN, and a queued sweep waits as
   `treasury_rent_exempt_minimum_insufficient`. Send the treasury SOL and press
   **Count** for it on the console's Home page; the next pass plans. The first
   sweep of a token also pays the treasury's token account rent, as the node
   answers it (0.000754475 SOL on 2026-12-16). To spare the treasury that
   rent, open the account from a wallet of your own:
   `spl-token create-account <mint> --owner <treasury address> --fee-payer <your keypair>`.
8. On EVM a deposit address's sweep waits as `deposit_nonce_unproven` while the
   address's pending nonce is not the one its confirmed block shows, and the log
   says "an EVM deposit address's sweep waits until its pending nonce is the one
   its confirmed block shows" with the `address`, `pending_nonce`, `next_nonce`,
   `cause` and `next_step`. A transaction from the address that the gateway did
   not sign clears it once it is that deep, and is an incident all the same:
   the deposit key signed it. A node answering a wrong count does not clear: fix
   or replace the provider. A gap below a sweep in a deposit address's nonces is
   filled by hand: `fill-nonce-gap` refuses it (`nonce_gap_not_at_the_treasury`),
   so send the address's own transaction at that nonce.
9. On Solana a deposit wallet can hold part of a token outside its associated
   token account: anyone can open another token account the wallet owns and
   pay into it, and the scanner credits the wallet for it. A sweep moves the
   associated account only; the rest stays credited at the wallet and in
   custody. To bring it in, move it into the associated account with the
   wallet's key (the mnemonic at its `derivation_path`), paying the fee from a
   keypair of your own so the wallet spends no SOL:
   `spl-token transfer --from <account> --owner <wallet keypair> --fee-payer <your keypair> <mint> <amount> <wallet address>`,
   where `spl-token accounts <mint> --owner <wallet address> -v` lists the
   accounts (the others marked `Aux`). The wallet's balance does not change, so
   nothing is credited or debited, and the next sweep takes it.
10. Deposits arrive faster than the sweeps take them: the network's
    `-sweep-withdrawal-` and `-sweep-planner` tasks succeed in `task_health` and
    the backlog below grows. Each address holds one live sweep at a time, and a
    pass reads the node once or more for every wallet it plans, so the node's
    rate bounds a pass: a provider plan with a higher rate, and `*_RPS` raised to
    it (per replica: each replica's client has its own limiter), lets each pass
    plan more. The sweep lane sends and settles one sweep a run whatever the
    rate, so past its ceiling no setting helps
    ([How fast the lanes go](../run/money-lanes.md#lane-pace)). Payouts spend
    the treasury only, so while the backlog drains, fund
    the treasury from outside and press **Count** for it on the console's Home
    page (door `treasury.count`) if payouts wait for treasury funds (the API's
    `treasury_underfunded`; [WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), item 2).

    ```sql
    SELECT kind, status, count(*), min(created_at)
      FROM withdrawals
     WHERE blockchain_id = '<network id>' AND kind <> 'payout'
       AND status IN ('queued', 'signing', 'broadcast', 'confirming')
     GROUP BY 1, 2;
    ```
11. On Solana a token's issuer (Circle for USDC, Tether for USDT) can freeze
    one address's token account. The planner answers that wallet
    `token_refused`, plans every other wallet as usual, and logs "a token
    refuses a deposit wallet's transfer, as an issuer's freeze does: its sweeps
    of the token wait" at WARN with the `deposit_wallet_id` and `address`, and
    the query above lists its deposit with that verdict. The
    same verdict and log line answer a token that refuses one address's
    transfer on EVM or Tron. Nothing is charged or set aside: the deposit stays
    credited, at the address and in custody, the planner asks again once a
    quiet period has passed, and the address is swept by itself once the
    issuer thaws the account. Settle the freeze with the issuer and the
    merchant. Until it lifts, this alert stays on for that asset (it reads
    deposits of the last 7 days), so another deposit of the asset that stops
    being swept raises nothing new: run the query above each day until the
    frozen deposit leaves those 7 days. Payouts spend the treasury only, so fund
    it from outside and press **Count** if they wait (item 10). A frozen
    treasury token account, or one that is not the treasury's, holds every
    sweep of that mint instead, uncharged: Sweep now answers
    `treasury_refuses`, the log says "a token's sweeps wait: the treasury's own
    account for it cannot receive it" at WARN, and a queued sweep waits as
    `treasury_token_account_unusable` (item 4). The next pass after it thaws
    plans them.

Nothing is swept or credited by the alert. It clears once a sweep of the wallet
confirms, or the planner finds the wallet empty or below its minimum. While it
stays on for an asset, it says nothing new of another deposit of that asset:
read the query above for those.

## SweepsWaitingForNativeFunds {#sweepswaitingfornativefunds}

Every sweep's fee, and its gas top-up's amount and fee, come out of the
ledger's native balance on its network (TRX, ETH, BNB, SOL, XRP): what that
account's ledger posted, less every active hold. Fees spend it and only native
deposits and the treasury's Count refill it, so a ledger paid in tokens runs
short in ordinary operation. The planner queues a sweep only while that balance
holds its fees (Sweep now answers `waiting` otherwise), so most of a shortage
shows as [DepositsNotSwept](#depositsnotswept). A sweep queued before the balance fell waits
unclaimed, spending no attempt, while the balance cannot hold its fee ceiling
(`max_fee_atomic`): `fiatless_sweeps_waiting_for_native_funds{network_id}`
counts those. The network's payouts hold their fees from the same balance.

```sql
SELECT account.blockchain_id, asset.asset_key,
       (SELECT coalesce(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0)
          FROM ledger_postings AS posting WHERE posting.ledger_account_id = account.id) AS posted,
       (SELECT coalesce(sum(hold.amount), 0)
          FROM active_ledger_holds AS hold WHERE hold.ledger_account_id = account.id) AS held
  FROM ledger_accounts AS account
  JOIN chain_assets AS asset ON asset.id = account.chain_asset_id
 WHERE asset.standard = 'native' AND account.status = 'active';
```

The exit: send the network's native coin to its treasury address, then press
**Count** for it under Treasury on the console's Home page (door
`treasury.count`), which credits what arrived to the ledger. The
sweep lanes claim the waiting sweeps at their next tick, the planner queues the
rest at its next pass, and the gauge reads 0. Nothing needs Retry.

## SweepNotOnChain {#sweepnotonchain}

A sweep or gas top-up was broadcast more than an hour ago, it is still
`broadcast` or `confirming`, and no transaction it signed is in a block.
`fiatless_withdrawal_unlanded_seconds{network_id, kind}` is the oldest such
one's age since its broadcast; the query under [PayoutNotOnChain](payouts.md#payoutnotonchain) lists them
with their kind. Each lane handles a sweep's or gas top-up's send as it
handles a payout's, so [PayoutNotOnChain](payouts.md#payoutnotonchain)'s steps for its family apply, with
the deposit address in place of the treasury for a sweep, which holds only its
own address. On EVM a gas top-up takes the treasury's next nonce, so
until it lands the network's payouts queue behind it
([WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue)): a node that keeps refusing its bytes logs
"the node refused an evicted EVM withdrawal's bytes" with its code and reason.
A sweep's or top-up's reconciliation and reorg cases are payout cases
([OutboundReconciliationNeedsAnOperator](payouts.md#outboundreconciliationneedsanoperator), [OutboundReorgCasesOpen](payouts.md#outboundreorgcasesopen)).

## DepositKeyDerivesAnotherAddress {#depositkeyderivesanotheraddress}

A customer address's key, at the derivation path its wallet recorded, derives
another address than the recorded one, so nothing can sign for that address's
money. The sweep lane signs nothing: the sweep ends unsigned and uncharged as
`deposit_key_mismatch`, and the wallet's asset is set aside at once under
`sweep_item`, not after five failures. On EVM and Tron the treasury checks the
same key before it signs a gas top-up: the top-up ends unsigned under the same
code, and the sweep waiting on it as `gas_top_up_failed`. Other wallets keep
sweeping. The network's page says which asset is not swept, and
`fiatless_deposit_keys_set_aside{network_id}` counts the wallet assets set
aside this way; [LaneItemSetAside](payouts.md#laneitemsetaside) does not count them. The money stays at
the address, in custody and on the ledger, so payouts cannot spend it until it
is swept.

```sql
SELECT quarantine.blockchain_id, deposit.address, wallet.derivation_path, quarantine.chain_asset_id,
       quarantine.quarantined_at
  FROM lane_item_quarantine AS quarantine
  JOIN deposit_wallets AS deposit ON deposit.id = quarantine.item_id
  JOIN wallets AS wallet ON wallet.id = deposit.wallet_id
 WHERE quarantine.quarantined_at IS NOT NULL AND quarantine.failure_code = 'deposit_key_mismatch'
 ORDER BY quarantine.quarantined_at;
```

The seed this api runs is not the one that issued the address, or the path was
edited. An address your install never issued was written with the api's database
password: [the database is compromised](../incidents/compromise.md#database).
Otherwise restore the seed (and passphrase) that issued it, recreate the `api`
(`docker compose --env-file /path/to/operator.env -f compose.yml up -d
--force-recreate api`), then press **Retry** beside the item under Needs
attention on the console's Home page (door `lane_items.return`): the next pass
plans the wallet again, and a key that still derives another address sets it
aside again. A seed that also derives another treasury halts the whole network
([TreasuryBindingHalted](recovery.md#treasurybindinghalted), in
[Treasury binding](../security/custody.md#treasury-binding)).

## BitcoinConsolidationStalled {#bitcoinconsolidationstalled}

Bitcoin's consolidation runs. Runs stuck in `queued` or `signing` never reach a
broadcast; [BitcoinConsolidationNotConfirming](#bitcoinconsolidationnotconfirming) fires for a run still in
flight, broadcast or not, after 12 hours. This is a withdrawal blocker rather
than an optimisation: payouts spend the treasury, so no consolidation means no
payouts once the current balance is spent.

The lane ends a stuck run by itself, so read why it has not yet:

- A node that does not answer, is still starting, or gives no fee estimate
  costs a run nothing. A run that holds coins sends the same signed bytes
  again each lease until the node answers.
- A broadcast run whose transaction is not on chain is sent again, byte for
  byte, every 30 minutes. Once a version has waited 2 hours, or the node
  refused it, the same coins are signed again when the node's estimate is
  above every rate the run was signed at. To push one the estimate never
  re-prices, raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the run's rate and
  recreate the `api` (`docker compose --env-file /path/to/operator.env -f
  compose.yml up -d --force-recreate api`; a `restart` keeps the old environment
  file); the policy
  applies to payouts too.
- A run whose every send the node refused gives its coins back once its
  attempts run out (`failure_code = 'every_send_refused'`), and one with a coin
  another transaction spent gives them back at once (`coins_spent_elsewhere`).
  The next run takes them again. One unanswered send is enough to keep the
  coins held: those bytes may be in a mempool.
- A send still waiting on the node when its worker's 2-minute lease ends is
  recorded as unanswered (`send_outcome_unknown`) before anything goes out
  again, and the log says "a Bitcoin consolidation send outlived its worker's
  lease". The next claim sends the same bytes as an attempt of its own and
  charges none of the run's attempts; whatever the slow worker hears back is
  dropped. As above, that run keeps its coins until a version lands or a coin
  is spent elsewhere.
- A run settles only on the version that spent its coins. If a reorg replaces
  its version with a twin (the same spend under another txid, possible with
  legacy `p2pkh` addresses), it retires as `coins_spent_elsewhere`; the twin's
  treasury output posts through the treasury funding gate, or a Count credits
  it while the gate is shut.
- A version of a run that already failed can still land, for example one a
  release before this one gave up on. Once the ingester records its spend the
  lane links it and the treasury credit posts; the run stays `failed`. Until
  then a treasury Count waits on `sweep_unlinked`.
- A run out of attempts that holds no coins is retired as `attempts_exhausted`
  when the next run opens.
- A run opens only once the deposit coins it would take reach
  `BITCOIN_SWEEP_MINIMUM_SAT` before its fee. One that holds less, opened
  under a lower minimum, is retired as `below_sweep_minimum` at its next claim,
  spending no attempt, and the next run opens once deposits reach the minimum. Coins that
  reach it before the fee but not after it wait, unpaid, for the fee to fall or
  for more deposits.
- One run takes at most 200 coins, largest first, and leaves out any coin
  worth no more than its own input fee at the run's rate, so dust never blocks
  a sweep; the rest wait for the next run. Only deposit wallets whose history
  sync `completed` are consolidated (see [WalletHistoryNeverCompletes](history.md#wallethistorynevercompletes)).
- A coin a coinbase paid (a pool paying a depositor in its blocks) is left out
  of every run until it is 100 blocks deep at the scanner's tip, about 17
  hours: the node refuses to spend it sooner. The first run after that takes
  it; nothing needs doing.
- One run is in flight per network. The next opens at the lane's next 30-second
  poll after it settles at `BITCOIN_CANONICAL_CONFIRMATIONS`, or once the
  network's Auto sweep interval has passed since the last run opened, when the
  network page sets one. At 6 confirmations that is about 200 coins every 60 to
  110 minutes, some 2,600 to 4,800 deposits a day.
  Busier deposit traffic piles up on deposit addresses while payouts drain the
  treasury; the count of `available` coins off the treasury address in
  `bitcoin_utxos` shows the backlog, and [DepositsNotSwept](#depositsnotswept) pages once a
  deposit has waited 6 hours.

```sql
SELECT run.id, run.status, run.attempt_count, run.max_attempts, run.failure_code,
       intent.txid, intent.fee_rate_sat_per_vbyte, attempt.status, attempt.started_at
  FROM bitcoin_sweep_runs AS run
  JOIN bitcoin_sweep_intents AS intent ON intent.run_id = run.id
  LEFT JOIN bitcoin_sweep_broadcast_attempts AS attempt ON attempt.sweep_intent_id = intent.id
 WHERE run.status IN ('queued', 'signing', 'broadcast')
 ORDER BY intent.created_at, attempt.started_at;
```

## BitcoinConsolidationNotConfirming {#bitcoinconsolidationnotconfirming}

A Bitcoin consolidation run has been in flight, broadcast or not, for 12 hours
without confirming. A broadcast run is sent again and re-priced as
[BitcoinConsolidationStalled](#bitcoinconsolidationstalled) describes, so one
still in flight this long does not confirm by itself: read why there, and push
or end it as it says. Payouts spend what consolidation brings to the treasury,
so this blocks them once the treasury's spendable coins run out.
