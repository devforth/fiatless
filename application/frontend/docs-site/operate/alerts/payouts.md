---
title: "Payouts"
external: [txpool_content]
---

# Payouts

Payouts that do not go out, land or settle, the treasury cases behind them, and payout approval.

## WithdrawalsNotLeavingTheQueue {#withdrawalsnotleavingthequeue}

Payouts are accepted but not claimed. Customer-visible. The alert counts payouts
alone: a sweep or gas top-up may wait queued for its gas, its funds or its quiet
period ([DepositsNotSwept](sweeps.md#depositsnotswept)), and [LaneMakingNoProgress](lanes.md#lanemakingnoprogress) pages for a sweeps
lane that finishes nothing. On EVM a gas top-up the node does not take holds the
treasury's nonce, and the payouts queue behind it ([SweepNotOnChain](sweeps.md#sweepnotonchain)).

1. Is the outbound lane heart-beating? If not, this is a lane alert, not a
   withdrawal one. Are payout sends held? The Payouts page shows **Hold
   sends** on, each queued payout says **Sends are on hold**, and
   `fiatless recovery-status` names the hold (set for a planned backup; a
   restore of a backup taken under it brings it back); each lane logs `a
   payout waits for an operator's hold on payout sends`. Switching **Hold
   sends** off ends it
   ([Holding payout sends](../run/backups-and-recovery.md#holding-payout-sends-for-a-planned-backup)).
   Did a transfer made outside Fiatless already pay it? A payout that a
   treasury incident's transaction paid exactly (its asset, amount and
   destination) waits as `needs_operator`: its page names that transaction
   and its case, and its lane logs `a payout waits: a treasury incident's
   transaction already paid it exactly`. Check that transaction on an
   explorer. If it paid this payout, **Fail payout…** on the payout's page. If
   it paid something else, **Send anyway** there (the page draws it only
   beside such a transaction), or answer **No** to **Was this a payout?** when you
   acknowledge the incident, which sends every payout it paid exactly; both
   take `custom:payouts.release_repeated`. The incident of a failed payout whose
   own send landed never asks: that transfer is a payout.
2. Is the treasury funded? Payouts spend the treasury only, so sweeps that
   stall starve them — see [DepositsNotSwept](sweeps.md#depositsnotswept). A Tron or EVM payout the
   treasury cannot fund waits with no `last_error`: each cycle its lane writes, per asset, the most the
   treasury can fund and the most the ledger covers (`treasury_payout_headroom`: `fundable`, `covered`,
   `read_at`), and the API (`treasury_underfunded`), the Payouts page and Home name every queued payout
   above `fundable` and within `covered` while that row is under 5 minutes old. A refill ends the wait at
   the lane's next cycle; a payout its own last check found short keeps `last_error`
   `treasury_funds_insufficient` until its next turn. A Solana payout that waits with
   `last_error` `treasury_rent_exempt_minimum_insufficient` needs the
   treasury's SOL to cover the payout and its fee and still keep its
   rent-exempt minimum as the node answers it (0.0003296 SOL on mainnet and
   devnet on 2026-12-16) and one consolidation's fee (two
   signatures), since the treasury pays the fee of every sweep. It waits
   unclaimed, spending no attempt. A treasury below that, or one that never
   held SOL, holds the network's sweeps too ([DepositsNotSwept](sweeps.md#depositsnotswept), item 7):
   send the treasury SOL and press **Count** for it on the console's Home page.
   On Bitcoin a coin a coinbase paid (a miner or pool paying the treasury)
   funds nothing, and is not in "Ready to pay out", until it is 100 blocks
   deep at the scanner's tip: the node refuses to spend it sooner. A payout
   only it would fund waits as `treasury_funds_insufficient` and spends no
   attempt. A Solana token payout that waits as `treasury_funds_insufficient`
   while the treasury holds the token in a second account
   (`spl-token accounts <mint> --owner <treasury address> -v` marks it `Aux`):
   payouts spend the treasury's associated token account only, but anyone can
   open another token account the treasury owns and pay into it, and the
   scanner credits that to the treasury. Move it into the associated account
   as [DepositsNotSwept](sweeps.md#depositsnotswept) item 9 does, with the treasury's keypair as
   `--owner`; nothing is credited or debited. The associated account frozen by the token's issuer reads as
   holding nothing, so the token's payouts wait by the same name until it thaws: settle it with the issuer
   ([DepositsNotSwept](sweeps.md#depositsnotswept), items 6 and 11).
3. Are they exhausted rather than queued? A withdrawal that spent every attempt
   is closed by the chain-neutral exhaustion lane; if that lane is down,
   nothing owns those rows. A Tron payout whose worker died mid-send is signed
   again once its send is proven absent, spending one attempt for that send;
   the attempt no worker recorded reads `send_outcome_unrecorded`. A Bitcoin
   payout whose worker died before it sent anything goes back to the queue at
   the lane's next cycle (`signing_lease_expired`), its last attempt too: then
   the exhaustion lane closes it, or, if it signed a version before, the lane
   parks it as an operator case.
4. On EVM, is the treasury's address lane held (`active_address_lanes`)?
   Payouts are serial per network. A consolidation holds the treasury only
   while it spends from it: a two-leg ERC-20 plan gives it back once its gas
   top-up settles.
5. Is a node read after the claim failing? One that goes unanswered spends no
   attempt: the payout goes back to the queue, its attempt refunded, with
   `last_error` naming the read, and waits the outage out. Tron's head block
   (`reference_block_unavailable`), Solana's blockhash
   (`blockhash_unavailable`) or destination token account
   (`destination_token_account_unknown`), an XRPL destination's trust line
   (`trust_line_unavailable`), and the EVM estimate, a Tron token transfer's
   simulations and the energy prices and token factor it is priced at
   ([PayoutsOverTheFeeLimit](#payoutsoverthefeelimit)), or the Solana, XRPL and Bitcoin dry run (item 9), including a
   price past the fee ceiling (`rpc_estimate_failed`). A dry run the node
   answers with "not now" waits the same way: Solana's cluster limits or an
   account in use, an XRPL `ter` or `tel` result (the fee under load, or
   `telCAN_NOT_QUEUE` when the node cannot apply it at once), and Bitcoin's fee
   floor, a full mempool, a replacement that pays too little, an unconfirmed
   chain or conflict that must clear, a coin the node has not seen yet
   (`missing-inputs`), a coinbase coin it still counts young (a lane node
   behind the scanner's: `premature-spend-of-coinbase`), a node still
   starting, or any error of the node's own
   (internal, database) rather than about the bytes or the request. A Bitcoin
   payout waits about ten minutes, the others about one. A coin the scanner saw
   another transaction spend waits until the UTXO ingester marks it spent, after
   the confirmation count, and the payout then takes other coins. A coin the
   node still calls missing six blocks after its first such answer (one twelve
   blocks old starts the wait again), with no spend the scanner saw, is gone,
   not unseen: that payout fails as `node_refuses_the_transfer` (item 9), and
   the coin stays in `bitcoin_utxos`, so report it as a defect. Fix the provider; a price past the ceiling
   waits until the fee falls or the ceiling is raised (on XRPL,
   `XRPL_OUTBOUND_FEE_DROPS` while the network's fee stays above it). An XRPL
   payout is not even claimed while the node's fee floor is above
   `XRPL_OUTBOUND_FEE_DROPS` (its `server_state`: the base fee times the load
   the node enforces, fee escalation included), since a payment under it is
   queued or refused and each window it missed would spend an attempt. It
   waits as `fee_below_node_floor`, spending no attempt; the log says once, at
   WARN, "the XRPL node's fee floor is above XRPL_OUTBOUND_FEE_DROPS: payouts
   wait, unclaimed and uncharged" with `fee_drops`, `floor_drops` and
   `next_step`, and at INFO once it is back under. To send meanwhile, raise
   `XRPL_OUTBOUND_FEE_DROPS` to at least `floor_drops` and recreate the `api`
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`;
   a `restart` keeps the old environment file). A Tron token payout whose
   energy at today's price needs a fee limit above what this deployment may sign
   waits unsigned as `network_fee_above_limit`, spending no attempt: see
   [PayoutsOverTheFeeLimit](#payoutsoverthefeelimit). What the
   node answers about the payout itself still spends the attempt: an unusable
   destination token account (one whose address only holds SOL someone sent it
   is not: the payout opens it, paying what its rent still lacks), an XRPL
   destination with no account
   (`trust_line_account_not_found`), an EVM transfer the node refuses to run
   other than by a token's revert, or whose gas passes the gas ceiling
   (`rpc_estimate_refused`). A JSON-RPC error body from `eth_estimateGas`
   counts as such an answer unless it is back-pressure (code -32005, -32007,
   -32603 or 429, or a message naming a rate or request limit, too many
   requests, a quota, capacity, or header not found), which waits as
   `rpc_estimate_failed`, refunded; a revert naming any of them is still the
   token's refusal.
   Back-pressure that arrives after the claim, before the payout is signed,
   spends no attempt either: on every network the scanner falling as many
   blocks behind as the confirmation count or opening its reorg fence
   (`canonical_checkpoint_unavailable`, see [ScannerBehindHead](scanners.md#scannerbehindhead)), and on EVM,
   Tron and Bitcoin a reorg case freezing an account the payout draws on
   (`ledger_account_frozen`, see [OutboundReorgCasesOpen](#outboundreorgcasesopen)). The payout goes
   out at the next claim once the scanner is back inside the count. On XRPL a
   payout also waits as `canonical_checkpoint_unavailable` while its node's
   validated ledger is more than 20 ledgers past the last ledger the scanner
   read, and a sweep waits the same way: a signed payment stays valid until
   the end of its ledger window, so a window starts no further from the scanner
   than that. The log says, at WARN, "an XRPL payout waits, uncharged, for the
   scanner to read up to its node's validated ledger" (for a sweep too) with
   both ledgers. It goes out once the scanner catches up. If the scanner
   is at the network's head (compare `observed_position` with a public
   explorer), the node answers with a ledger the network does not have: point
   `XRPL_NODE_URL` at a node you trust and recreate the `api`. On Tron and
   Bitcoin, another replica's payout taking the treasury funds or coins this
   claim's gate counted (`treasury_funds_insufficient`) spends none either: the
   payout waits as one the treasury cannot fund.
   A cycle its time budget or a stop cut before signing finished spends no
   attempt on Bitcoin and XRPL: the payout goes back as `signing_interrupted`
   (a Bitcoin consolidation run goes back the same way). Seen on every cycle,
   the database answers slower than the lane's cycle: check its load and slow
   queries; the payout goes out once a cycle finishes. A signing that committed
   though its cycle never learned it keeps the payout `signing` until its lease
   lapses: a Bitcoin payout then sends those bytes again, and an XRPL one waits
   for their ledger window to close. An XRPL payout signed again at its
   sequence before the node's validated ledger moved would be the bytes it
   already holds: it waits as `validated_ledger_unchanged`, spending no
   attempt, and signs anew once the ledger moves. If it stays there, the node's
   ledger is stuck (its `server_info` `validated_ledger.seq` does not move):
   point `XRPL_NODE_URL` at a node that follows the network and recreate the
   `api`. A Solana payout signed under a blockhash another payout alike (the
   same destination, asset and amount) already signed under would be that
   payout's bytes: it waits as `blockhash_unavailable`, spending no attempt,
   and signs anew once the node's blockhash moves. If it stays there, the
   node's finalized blockhash does not move: point `SOLANA_NODE_URL` at a node
   that follows the cluster and recreate the `api`.
   An XRPL node that answers a payout's or a sweep's command with more than
   4 MiB (`last_error` reads `answered with more than 4 MiB`) is broken, or a
   proxy in front of it is: no answer to those commands comes near that. Point
   `XRPL_NODE_URL` at another node and recreate the `api`.
6. On XRPL, is the treasury's trust line of the currency refused for more than
   its balance? A payout waits for funds only while the line is short or
   missing. One from a line its issuer or this deployment froze, one the
   issuer has not authorized, or an issuer whose approval was withdrawn fails
   on its first attempt with the refusal as `failure_code` (for example
   `trust_line_is_frozen_by_the_issuer`), and "Ready to pay out" shows none of
   that currency. So does every payout of a currency whose issuer set Global
   Freeze (`issuer_global_freeze`) or charges a transfer fee
   (`issuer_transfer_fee_unsupported`: the lane never signs the SendMax a fee
   needs). Both are read from the issuer's account beside the treasury's line,
   so the next reading, within about ten minutes, shows the issuer lifting
   either. Lift this deployment's freeze or settle it with the issuer, then
   send a new payout. A currency whose issuer keeps a transfer fee cannot be
   paid out through Fiatless: check the issuer's `account_info` (no
   `lsfGlobalFreeze` but `lsfDefaultRipple` in `Flags`, `TransferRate` absent
   or `1000000000`) before `approve-xrpl-issuer`. An issuer whose NoRipple sits
   on its side of both the treasury's and the destination's line (one without
   DefaultRipple when the lines were made) lets no payment ripple through it:
   the payout fails on its first attempt as `issuer_blocks_rippling`, and "Ready
   to pay out" reads 0 for the currency until a payout of it passes. NoRipple on
   one of the two lines does not block. The issuer clears it with a `TrustSet`
   carrying `tfClearNoRipple` on the line, and sets DefaultRipple for new ones.
   The issuer is read by its own account, so a pseudo-account issuer such as an
   AMM (`Sequence` 0) reads normally, and an issuer the node cannot read holds
   back that currency's payouts and no other.
7. On Tron or EVM, does a token refuse the transfer? Every TRC-20 payout is
   simulated from the treasury before it is signed (`TriggerConstantContract`),
   and every ERC-20 payout is estimated. A transfer that reverts, as USDT's or
   USDC's blacklist or pause makes it, or asserts, as Ethereum USDT's SafeMath
   does on a balance it cannot pay (geth answers `invalid opcode: INVALID`,
   reth and today's public providers `EVM error: InvalidFEOpcode`), fails on its
   first attempt, unsigned and burning no fee, once the lane has asked again.
   It reads the treasury's token balance at the head (on EVM at one canonical
   block, which answers every question after it): short of the amount (a spend
   that came after the lane's reading), the payout waits as one the treasury
   cannot fund (`treasury_funds_insufficient`), spending no attempt, and an
   unanswered read waits as `rpc_estimate_failed`. A treasury its issuer froze
   and emptied reads short too: check the token's blacklist before funding it,
   since USDT takes a transfer into an address it froze. With the amount there, the
   transfer is asked again: passing now (a refill landed in between), a Tron
   payout pays and an EVM payout waits one retry as `rpc_estimate_failed`.
   Refused again, the lane tries the treasury's transfer to itself: if
   that is refused too (on Tron only while the balance, read once more, still
   holds the amount; short, the payout waits as above), the issuer froze the
   treasury or paused the token, the
   payout fails as `token_refuses_the_treasury`, and "Ready to pay out" reads 0
   for that token (a row in `treasury_transfer_refusals`). Otherwise the token
   refused this destination or amount, the payout fails as
   `token_refuses_the_transfer`, and payable is unchanged. Settle it with the
   issuer, then send a new payout: the first one that simulates cleanly clears
   the row (on EVM only a refusal recorded before that payout was claimed; a
   newer one stands for the next). The sweep planner asks the token the
   treasury's own transfer as well,
   before it plans any sweep of it, so the same freeze or pause holds that
   token's sweeps, uncharged and named, instead of moving deposits into a
   frozen treasury (USDT refuses only its sender) or spending their attempts
   ([DepositsNotSwept](sweeps.md#depositsnotswept), item 6). A TRC-20 simulation passes only
   when the transfer returns true or
   logs the token's Transfer of its amount from the treasury to the destination:
   Tron USDT's transfer returns false when it succeeds, and logs that Transfer.
   One that returns false or nothing and logs no such Transfer moved nothing,
   and is refused like a revert. A payout still confirms only on its transfer
   (the treasury's debit and the destination's credit of its amount; see
   [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)): one that moved none of its asset after all
   settles as `protocol_execution_failed` with its principal released, its fee
   posted and `payout.failed` sent. On EVM an ERC-20 that returns false is
   sent, since an estimate does not read the return, and settles the same way.
8. On Bitcoin, is a payout sending the same bytes again? A payout whose send
   went unanswered or was refused goes back to the queue with its coins held,
   and each later claim sends the dearest version it signed again, byte for
   byte. It signs the same coins again only when the node's estimate is above
   every rate the payout was signed at and both its coins and the ledger's
   balance can pay that fee. A send the node refuses while it starts
   (`node_not_ready`) or on its fee floor (`fee_below_node_floor`: its mempool
   or relay minimum, or a replacement that pays too little) spends no attempt,
   whether its claim signed a dearer version or sent an earlier one, and
   neither does a re-send the node does not answer (`send_outcome_unknown`);
   each waits about ten minutes. A send still waiting on the node when its
   claim's 2-minute lease ends is recorded unanswered before anything goes out
   again (the log says "a Bitcoin payout send outlived its worker's lease"),
   and the next claim sends its bytes under an attempt of its own; whatever the
   slow worker hears back is dropped. Every new version first runs past the node's
   mempool (item 9): a first version under its floor waits unsigned, and a
   dearer one it will not take is never recorded, the dearest version it was
   given going out again instead. So an estimate that keeps rising under the
   node's floor runs nothing out. To push one the estimate never re-prices,
   raise `BITCOIN_OUTBOUND_MIN_FEE_RATE` above the payout's rate and recreate the
   `api` (`docker compose --env-file /path/to/operator.env -f compose.yml up -d
   --force-recreate api`; a `restart` keeps the old environment file); one
   whose coins or balance cannot pay more waits for the node's floor to fall.
   Anything else the node refuses about the bytes of a recorded version spends
   the attempt, and a payout out of attempts is parked (see
   [OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)).
9. On Solana, XRPL or Bitcoin, did the node refuse the payout? Each payout is
   run by the node before it is signed: Solana's `simulateTransaction` under its
   latest blockhash, XRPL's `simulate` (rippled 2.4 and later), and Bitcoin's
   `testmempoolaccept` of the version about to be recorded, which the node
   never relays. One the node would include and fail, or refuses outright (on
   Bitcoin a reject reason, or bytes it cannot decode or that break the
   network's rules), fails on its first attempt as `node_refuses_the_transfer`,
   unsigned and burning no fee. The node's answer (a Solana TransactionError, an
   XRPL engine result, Bitcoin's reject reason) is in the lane's warning "the
   node refuses a payout; it fails unsigned" with the payout's `withdrawal_id`,
   never in its `failure_message`, which the merchant reads. "Ready to pay out"
   then reads 0 for that asset (a row in `treasury_transfer_refusals`, which
   needs no custody reading) until a payout of it passes the dry run. When the
   answer is about this payout (a new account it would leave below rent, a
   dust output), send the next payout; otherwise settle the cause first. On
   XRPL an answer about the destination fails that payout alone, by a code
   that names the cause in its `failure_message` too, and leaves "Ready to pay
   out" as it was: `destination_account_below_reserve` (`tecNO_DST_INSUF_XRP`:
   the destination has no account, and a payment that creates one must carry
   at least the network's base reserve), `destination_account_not_found`
   (`tecNO_DST`), `destination_tag_required` (`tecDST_TAG_NEEDED`) and
   `destination_refuses_the_sender` (`tecNO_PERMISSION`: the destination takes
   payments only from senders it authorized). The merchant changes the payout
   and sends it again. A Bitcoin payout below its
   destination's dust limit never reaches the node: the API refuses it with
   `amount_below_dust_limit`, and one queued before that rule fails on its first
   claim with that code, unsigned, leaving "Ready to pay out" as it was. A dry run that finds the treasury
   short (Solana's lamports or token account, XRPL's XRP) waits for funds as a
   raced gate does, spending the attempt. A node without the method or one that
   withholds it (rippled before 2.4, an HTTP 403 from a proxy or from Bitcoin
   Core's `rpcwhitelist`), or one that will not take the request (on Bitcoin a
   parameter of the wrong value or type), leaves the payout to the checks above
   and the send, unchecked: the lane logs a warning, and such a payout clears no
   refusal. Allow the method on the node (add `testmempoolaccept` to
   the RPC user's `rpcwhitelist`) to restore the check. A Bitcoin dry run
   unanswered within 20 seconds is no answer (item 5).
10. Can the payout never be paid? One its lane set aside ([LaneItemSetAside](#laneitemsetaside)),
   such as a payout of a token no longer enabled for withdrawals, or a queued
   one requested more than an hour ago, such as an XRPL payout whose issuer's
   account cannot be read, is failed by a person once its cause cannot be fixed.
   The hour counts from the request, not from the payout's last return to the
   queue, so the door also takes one its lane put back moments ago and would
   still pay (`last_error` says why it went back, such as
   `expired_without_inclusion`). Press **Fail payout…** beside a set-aside payout under Needs
   attention on Home, or on the payout's own page an hour after it was
   requested (the door needs `withdrawals.fail`, which no seeded role holds).

   It fails as `failed_by_operator`: any holds go back to the ledger, its
   set-aside case ends and the merchant gets `payout.failed`, all audited
   under your name. Nothing is sent. The door refuses a payout that is not
   queued (`payout_not_queued`), one its lane has not set aside that was
   requested less than an hour ago (`payout_still_in_its_lane`), and one that
   signed a transaction that can still land (`signed_send_may_land`): a Tron, Solana or
   XRPL one until the chain is past its expiry, and a Bitcoin or EVM one always,
   since those stay with the payout's own case. While a point-in-time recovery
   is open it also refuses until the recovery shows the old database did not
   pay the payout (`recovery_not_settled`, and `transfer_pays_this_payout` with
   the `recovery-match-payout` command for one it did): see [Recovering after a
   restore](../run/backups-and-recovery.md#recovering-after-a-restore), step 2.
11. On EVM, does `last_error` say `treasury_nonce_drift`? The node reports a
    treasury nonce pending that the gateway never allocated, and the network's
    payouts wait for it, unclaimed and spending nothing: see
    [TreasuryNonceDrift](#treasurynoncedrift).
12. Does a payout the ledger covers fail `insufficient_balance`? The payout
    gates, a payout's check before it is signed, the reservations and the
    sends' solvency checks, the sweeps' fee gate and the treasury page read
    each ledger account's posted total from `ledger_account_balances`,
    which the statement that posts keeps. This check lists every account
    whose total differs from its postings, and lists none unless something
    wrote past the schema's triggers:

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

    A row is a defect: save the output and report it. Then set each total
    back to its postings as the schema owner (the role migrations run as),
    which holds every posting write until it commits (nothing else writes a
    total):

    ```sql
    BEGIN;
    LOCK TABLE public.ledger_postings IN SHARE ROW EXCLUSIVE MODE;
    ALTER TABLE public.ledger_account_balances DISABLE TRIGGER ledger_account_balances_follow_postings;
    INSERT INTO public.ledger_account_balances AS balance (ledger_account_id, posted)
    SELECT account.id, COALESCE((
               SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
                 FROM public.ledger_postings AS posting
                WHERE posting.ledger_account_id = account.id), 0)
      FROM public.ledger_accounts AS account
        ON CONFLICT (ledger_account_id) DO UPDATE SET posted = EXCLUDED.posted;
    ALTER TABLE public.ledger_account_balances ENABLE TRIGGER ledger_account_balances_follow_postings;
    COMMIT;
    ```

    The check then lists none. A payout that failed meanwhile stays failed:
    the merchant creates a new one.

## PayoutsOverTheFeeLimit {#payoutsoverthefeelimit}

A Tron TRC-20 payout waits unsigned because the fee limit its transfer needs at
today's energy price is above what this deployment may sign.
`fiatless_withdrawals_over_the_fee_limit{network_id, kind}` counts them; the
alert reads `kind="payout"`, and a token sweep over the limit waits the same
way, refunded, until the price falls ([DepositsNotSwept](sweeps.md#depositsnotswept), item 4). Before it
signs, the lane prices the payout: the dearer of its own simulation and the same
transfer into a fresh address (a recipient that empties its balance first is
written as a new holder), every opcode at the highest dynamic energy factor it
can be charged before the payout expires, a 64th more for a nested call, times
`getEnergyFee`. That factor is the token's own (`energy_factor` in the node's
`/wallet/getcontractinfo`, absent when 0) after one maintenance period's rise
(`getDynamicEnergyIncreaseFactor`), at most the chain's highest
(`getDynamicEnergyMaxFactor`); a transfer that calls another contract is priced
at the highest. A node that reports dynamic energy on (`getAllowDynamicEnergy`
1) but either factor as 0 or not at all is no answer: the payout waits as
`rpc_estimate_failed`, refunded, as it does when the node is down. Above
`TRON_OUTBOUND_FEE_LIMIT_SUN`, or above
its hold (that limit plus 400000 sun) less 400 bytes of bandwidth at today's price, it is
not signed: signed short, it would run out of energy, burn its whole limit and
fail. It waits in `queued` with `last_error` `network_fee_above_limit`, spending
no attempt and burning nothing, and is priced again at each retry, about every
30 seconds. When even a new holder's figure is past the limit, the whole token
is held by one row in `outbound_fee_limit_holds`, written again at each of the
claimed payout's retries and lapsing 10 minutes after the last: its other
payouts stay queued, unclaimed and unwritten, so payouts of other assets go out
meanwhile and only the claimed one asks the price each retry. Once a payout of
the token fits again, or a new holder's figure does while the claimed one's own
transfer costs more, the row is deleted and its payouts are claimed again,
oldest first. If the claimed one leaves the queue (failed by its own check, by
the door below or by the reaper), the row holds nothing and the token's next
payout is priced at its next cycle. A payout with every attempt spent
stays due, so the reaper fails it, and one its own last check found short of
treasury funds (`treasury_funds_insufficient`) keeps that reason. The merchant sees
`waiting_reason` `network_unavailable`, and the console's Payouts page says
"Waiting for the network fee to fall" on each of the token's queued payouts. The log
says once per token, at WARN, "a Tron token payout needs a fee limit above what
this deployment may sign at today's energy price" with `fee_limit_sun`,
`limit_sun`, `energy_price_sun` and `next_step`, and at INFO once one fits
again. Mainnet USDT, at the highest factor, needs 132,499 energy into a new
holder, 13.25 TRX at 100 sun an energy, so the 15 TRX default covers it up to
113 sun; USDD, at factor 0, needs 33,788 and is covered up to 443 sun. Tron's
energy price was 210 sun from September 2024 to August 2025 and 420 sun before
that.

1. Read the price: `getEnergyFee` in the node's `/wallet/getchainparameters`.
   Once it falls back, the claimed payout goes out at its next retry and the
   token's other payouts are claimed behind it.
2. To send meanwhile, raise `TRON_OUTBOUND_FEE_LIMIT_SUN` to at least the logged
   `fee_limit_sun` (each payout then holds it plus 400000 sun), then recreate
   the `api`
   (`docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`;
   a `restart` keeps the old environment file). Every payout then holds the
   larger fee against the ledger's TRX balance and needs the treasury to hold
   it beside the payout: see [WithdrawalsNotLeavingTheQueue](#withdrawalsnotleavingthequeue), item 2.
3. To give one up instead, fail it with **Fail payout…** on its page once it
   was requested an hour ago ([WithdrawalsNotLeavingTheQueue](#withdrawalsnotleavingthequeue), item 10). It
   signed nothing, so the door takes it.

A Super Representative vote that raises the energy price, the highest factor or
its rise per period, and takes effect inside a payout's 60-second expiration,
can still run that one payout out of energy: it burns its fee limit, inside its
hold, and fails as `protocol_execution_failed`. The next payout is priced at the
new figures.

On Bitcoin the alert counts payouts the node prices above
`BITCOIN_OUTBOUND_MAX_FEE_RATE`: its `estimatesmartfee` at
`BITCOIN_OUTBOUND_CONFIRMATION_TARGET` blocks answered more. Every queued payout
of the network waits unclaimed with `last_error` `network_fee_above_limit`,
spending no attempt, and the merchant sees `waiting_reason`
`network_unavailable`; one waiting on the treasury keeps
`treasury_funds_insufficient`. Consolidations wait the same way. Neither lane
fails: the log says once, at WARN, "the node prices Bitcoin payouts above
BITCOIN_OUTBOUND_MAX_FEE_RATE", and at INFO once the estimate fits again, when
the payouts go out and lose the name.

1. A test network's estimate can stay far above what its blocks pay: signet
   asked about 2,000 sat/vB at every target up to 12 blocks while 2 sat/vB
   confirmed. Set `BITCOIN_OUTBOUND_CONFIRMATION_TARGET` to `144` there and
   recreate the `api` as in step 2 above.
2. On mainnet, wait for the estimate to fall, or raise
   `BITCOIN_OUTBOUND_MAX_FEE_RATE` to at least the logged estimate and recreate
   the `api`: every payout then pays that rate. Do not raise it on a node you
   do not trust; a node that inflates its estimate is what the ceiling stops.
3. To give one up instead, **Fail payout…** on its page takes it once it was
   requested an hour ago: it signed nothing.

## PayoutNotOnChain {#payoutnotonchain}

A payout was broadcast more than an hour ago, it is still `broadcast` or
`confirming`, and no transaction it signed is in a block (a reverted one does
not count). `fiatless_withdrawal_unlanded_seconds{network_id, kind}` is the
oldest such one's age since its broadcast, by kind: this alert reads payouts,
and [SweepNotOnChain](sweeps.md#sweepnotonchain) sweeps and gas top-ups. Nothing else pages for an EVM payout
whose bytes the node keeps refusing: its lane does not fail, and no case opens
until its nonce is taken.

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

* **EVM.** The reconciliation task sends the payout's exact bytes again while a
  healthy node does not hold them, its nonce is unconsumed and the base fee is
  within its cap. A node that refuses them logs "the node refused an evicted
  EVM withdrawal's bytes" with its code and reason every cycle: remove the
  reason (for `insufficient funds`, fund the treasury) and the next send lands.
  A max fee below the base fee waits for the fee to fall. A payout whose nonce
  another transaction took is flagged `nonce_consumed_elsewhere`, and the
  consumed-nonce door fails it ([OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)). A
  payout signed above a nonce nothing fills never lands: the treasury's nonce
  at the latest block (`eth_getTransactionCount` at `latest`) stays below the
  payout's, and the lane sends its bytes again every cycle, or the node keeps
  them as a future transaction. Fill the gap below it, lowest nonce first:

  ```
  fiatless fill-nonce-gap -withdrawal <id> -nonce <n> -operator <name> -reason "<what you checked>"
  ```

  The door records your request, audited as
  `withdrawal.nonce_gap_fill_requested`, and the reconciliation task signs a
  zero-value transfer from the treasury to itself at that nonce, with the
  network's own signer, once it reads the treasury's nonce at the scanner's
  latest canonical block to be exactly that one. It records the bytes before
  it sends them, sends them again while no node holds them and that block
  shows the nonce empty, and marks the fill `filled` once the nonce is taken,
  by the fill or by anything else: the task reads it taken at the block the
  confirmation policy calls confirmed, keeps that answer in
  `evm_nonce_consumption_proofs`, and ends the fill once that block has sunk
  below the deepest reorg the scanner follows (`EVM_MAX_REORG_DEPTH`) while
  still canonical. A reorg above it can empty the nonce again, and the same
  bytes then go out again. The payout's own bytes
  land at the next nonce and settle as usual. The fill
  burns its fee from the treasury; on a network whose treasury the ledger
  counts, that fee posts as an outside outflow beside an `outside_outflow`
  treasury incident on the fill's hash, which you acknowledge as the fill's
  fee. The door refuses a nonce any payout or gas top-up
  of ours was ever signed at (its bytes may still land: that payout has its own
  exit), one not below the payout's own, a second fill of the same nonce, and a
  gap at a deposit address below a sweep (`nonce_gap_not_at_the_treasury`: send
  that address's own transaction at the nonce);
  the task refuses one that is no longer the empty nonce when it reads the
  chain (`nonce_already_taken`, `lower_nonce_empty`: request the lower one
  first). Read what happened with:

  ```sql
  SELECT id, nonce, status, refusal_code, tx_hash, requested_by, updated_at
    FROM evm_nonce_gap_fills
   WHERE withdrawal_id = '<withdrawal id>'
   ORDER BY nonce;
  ```
* **Tron, Solana and XRPL.** A signed send expires. Once its window has closed
  and the scanner has read every block that could hold it, the lane proves it
  absent and claims the payout again, or fails it once its attempts are spent,
  and this alert clears. A payout still here is waiting on that proof: is the
  scanner behind or halted ([ScannerBehindHead](scanners.md#scannerbehindhead), [ScannerHalted](scanners.md#scannerhalted)), or is
  the payout lane not running? On Solana, whose sends carry no priority fee, a congested cluster can expire every
  attempt: the payout fails as `attempts_exhausted` after about 15 minutes, nothing paid
  ([When the cluster is congested](../connect/bitcoin-solana-xrpl.md#solana-congestion)).
* **Bitcoin.** A signed transaction never expires, and nothing sends a version
  the node accepted again. Ask the node for it
  (`bitcoin-cli getmempoolentry <txid>`). If the node dropped it, send the dearest version yourself
  (`bitcoin-cli sendrawtransaction <raw> 0`; the query is under
  [OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)): every version spends the same
  coins, so at most one confirms, and the lane settles whichever lands. One
  out of attempts is parked there as an operator case. A node that answers
  `bad-txns-inputs-missingorspent` lost a coin of the payout to another
  transaction: once the UTXO ingester records that spend, the payout is parked
  as `bitcoin_signed_coins_spent_elsewhere`, and its door is there too.

Nothing is released or re-signed by the alert; it clears once a version lands.

## OutboundReconciliationNeedsAnOperator {#outboundreconciliationneedsanoperator}

The lane could not determine what happened on chain and parked the case rather
than guessing. On EVM two things still work a parked payout without you (not
one parked on invalid evidence). The reconciliation task sends its exact signed
bytes again whenever a healthy node does not hold them, the treasury nonce is
still unconsumed at the scanner's latest block and the base fee is within the
cap. And when the scanner records that exact transaction, the task adopts it and
the payout settles as usual, whatever its case says. Otherwise the funds stay
uncertain until the bytes land or the nonce is taken. A node that answers those
sends with a refusal does not fail the task; see [OutboundReorgCasesOpen](#outboundreorgcasesopen) for
the log line and what to do.

A sweep's or gas top-up's case is a payout case too, here and below: the same
table, steps and doors, listed under Payouts on the console with its kind and
told to no merchant. An EVM sweep's nonce is its deposit address's, not the
treasury's.

On EVM, `attention_reason_code` says why it was parked:

* `reconciliation_attempts_exhausted` — the retries ran out;
  `last_safe_error_code` says on what. A signed max fee below the head's base
  fee spends no attempt, and neither does a node that did not answer
  (`reconciliation_lookup_failed`, `reconciliation_nonce_lookup_failed`), so
  neither a fee spike nor an outage escalates a case: it waits in retry. What
  still runs the budget out is a node that answers and refuses, such as resends
  it keeps refusing (`reconciliation_send_failed`).
* `max_fee_below_base_fee` — a flag beside a broadcast payout that no block
  takes at its fee. If the node lost it, the same bytes go out again once the
  base fee is back within its cap.
* `nonce_consumed_elsewhere` — a flag: another transaction from the treasury
  took the payout's nonce. Our key signed something the gateway did not send;
  treat it as an incident.
* `ledger_insolvent` or `ledger_account_frozen` — no node was ever given the
  payout's bytes, and for 30 minutes the send authorization refused them
  because the ledger's posted balance no longer covered its holds, or an
  account it draws on stayed frozen (see
  [OutboundReconciliationNotResolving](#outboundreconciliationnotresolving)). The payout held its network's nonce
  lane all that time, so the case parks and the task sends the exact bytes, as
  for any parked case: the payout is paid over the shortfall, and settles
  as usual. Find what took the balance (a credit a reorg reversed, a failed
  payout re-included as succeeded, a fee charged past its hold), credit the
  ledger if it is owed, and resolve the case.

A flag moves nothing by itself, and the payout keeps its holds; it closes
itself if the exact bytes land.

On Bitcoin, `attention_reason_code` is `bitcoin_signed_attempts_exhausted`,
when the payout's attempts ran out (each version it signs spends one unless the
node refuses it on its fee floor or while it starts, and so does each send the
node refuses over its bytes), or
`bitcoin_signed_coins_spent_elsewhere`, when a confirmed transaction that is not
the payout's spent one of its coins; treat the second as an incident. A Bitcoin
transaction never expires, so neither releases anything: the payout keeps its
holds and coins, and the lane adopts any version of it that lands and settles
it as usual. Once you have established why the node refused the bytes and that
it now takes them, send the dearest version yourself with
`bitcoin-cli sendrawtransaction <raw> 0`. Every version spends the same coins,
so at most one can confirm, and the lane adopts it once the scanner records it;
then resolve the case as below.

A payout parked as `bitcoin_signed_coins_spent_elsewhere` can never land: every
version spends the coin that went to the other transaction, whose hash is the
coin's `bitcoin_utxos.spent_by_txid`. Check on chain whether this transaction
paid the payout's destination its amount. If it did, it is this payout: a
version a third party altered in flight (possible only from a legacy `p2pkh`
treasury), or the payout made by hand with the treasury key. Confirm the payout
on it:

```
fiatless settle-spent-payout -withdrawal <id> -spender-is-this-payout -operator <name> -reason "<what you checked>"
```

The payout ends `confirmed` on that transaction and the merchant gets
`payout.confirmed` (one that was queued gets `payout.broadcast` first).
The ledger counts that transaction's treasury movement once: the treasury
funding branch posted it already where it runs, a Count counted it if one read
the treasury at or above its block, and otherwise the door posts it as the
branch would. So both holds go back instead of posting the amount and fee
again, and the transaction's link to the payout keeps the branch from posting
it later. Any of its coins no transaction spent go back to the treasury, its
cases close, a reorg case too, all audited under your name. Acknowledge the
`reserved_input_spent` incident the branch raised for it
([TreasuryIncidentsUnacknowledged](#treasuryincidentsunacknowledged)). Until you act, the payout's holds and
that debit both count against what the ledger can pay out. The door refuses
a payout no such transaction paid (`spender_not_proven_paid`), one a live
claim holds or that never signed (`payout_not_awaiting_its_coins`), and a
payout of another family (`payout_not_bitcoin`, naming its network): both
spent-coins doors are Bitcoin's.

If the transaction did not pay the destination, fail the payout:

```
fiatless fail-spent-payout -withdrawal <id> -spender-is-not-this-payout -operator <name> -reason "<what you checked>"
```

It fails as `coins_spent_elsewhere`: both holds go back to the ledger, any of
its coins no transaction spent go back to the treasury, its cases close, a
reorg case too, and the merchant gets `payout.failed`, all audited under
your name. The door refuses a payout with no signed version, or one that is
neither queued, broadcast nor left `signing` by a claim whose lease lapsed
(`payout_not_awaiting_its_coins`, as while a live claim holds it), and one with
no confirmed spend of its coins that is none of its versions and does not pay
its destination the amount (`coins_not_proven_spent_elsewhere`): the spend
counts once the UTXO ingester records it. It also refuses one such a spend
paid (`spender_paid_this_payout`): a paid payout is confirmed, never failed;
and a payout of another family (`payout_not_bitcoin`).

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

Resolution is an audited operator action. Read the case, establish the on-chain
truth from a second source, then resolve it through the audited path,
**Resolve** on the case in the console's Cases (**It is on chain** or **It
will not land**, with a reason; it takes `custom:cases.resolve`, which no
seeded role but `security_admin` holds), rather than by updating rows.
Resolving or cancelling
closes the case, and its set-aside mark if it had one, and nothing else: no hold
is released, the nonce stays the
payout's, and the payout stays in `signing`. Unless the case was parked on
invalid evidence, the lane keeps sending its exact bytes while the nonce is
unconsumed and settles the payout from canonical evidence once they land. A
payout that must not be paid ends only when another transaction takes its
nonce, through the door below.

A payout whose nonce was taken has one more exit, and it is a person's. The
reconciliation task reads the treasury's nonce at the block the chain's
confirmation policy calls confirmed, where a full node keeps state, for a
payout in reconciliation, one flagged `nonce_consumed_elsewhere`, or one whose
block a reorg took after settlement linked it (`confirming` with an open reorg
case), and records the node's answer in `evm_nonce_consumption_proofs`, with
the deepest reorg the scanner follows (`EVM_MAX_REORG_DEPTH`, 128 by default),
once it is past the payout's while the payout's own hash is not on chain. The
door accepts such a proof only once its block has sunk below that depth (with
a count, `max(count, depth + 1)` below the scanner's next block: about 26
minutes on Ethereum after the transaction that took the nonce mines) and is
still canonical; meanwhile the payout is not read again, and a rewind that
orphans the block lets the task read a fresh proof. A proof recorded before
this rule names no depth and is taken again. That proof moves nothing. With it,
fail the payout from the console's Cases (Outgoing), beside its case, once
you have checked on chain that the transaction which took the nonce is not this
payout: the door records your attestation of exactly that. The payout fails
with `nonce_consumed_elsewhere`, both of its holds go back to the ledger and
every open case closes, its reorg case too, which lifts that case's account
freeze, and its set-aside cases end; all of it audited under your name. The door refuses without the proof,
while a reconciliation of the payout is running, and for a payout no longer
waiting on its signed nonce. A linked payout a reorg took has no reconciliation
case, and the console does not offer the door beside a reorg case yet. Read the
proof with:

```sql
SELECT allocation.nonce, intent.tx_hash, proof.block_position,
       proof.block_hash, proof.account_nonce, proof.observed_at
  FROM evm_nonce_allocations AS allocation
  JOIN signed_transaction_intents AS intent
    ON intent.evm_nonce_allocation_id = allocation.id
  LEFT JOIN evm_nonce_consumption_proofs AS proof
    ON proof.blockchain_id = allocation.blockchain_id
   AND proof.address = lower(allocation.address)
   AND proof.nonce = allocation.nonce
 WHERE allocation.withdrawal_id = '<withdrawal id>';
```

## OutboundReconciliationNotResolving {#outboundreconciliationnotresolving}

A payout case has stayed open for an hour. Back-pressure spends no attempt, so
a node that cannot answer keeps a case waiting in `retry` rather than parking
it, and nothing else pages. `last_safe_error_code` names what keeps failing:

```sql
SELECT id, blockchain_id, withdrawal_id, last_safe_error_code, last_error_at, attempt_count
  FROM outbound_reconciliation_cases
 WHERE status IN ('pending', 'retry', 'running')
 ORDER BY created_at;
```

`reconciliation_lookup_failed` and `reconciliation_nonce_lookup_failed`: the
network's node does not answer the transaction, nonce or head read; fix or
replace the provider. `reconciliation_max_fee_below_base_fee`: the signed fee
cap is below the base fee, and the bytes go out once it falls. A case the lane
stopped claiming, or one on `canonical_send_deferred`: the scanner is not
healthy, and no case is claimed until it is; see [ScannerStreamStalled](scanners.md#scannerstreamstalled).

The send authorization's other refusals are named too, and none spends an
attempt. `canonical_send_not_admitted`: the payout's network, asset or signer
no longer admits a send (withdrawals disabled, an asset or chain switched off,
an allowlist revision not yet adopted); it waits until that is undone and
never parks, holding its network's other payouts behind its nonce meanwhile:
switch the asset back on. `ledger_insolvent`: the ledger's posted balance no longer covers
its holds. `ledger_account_frozen`: a reorg case froze an account the payout
draws on ([OutboundReorgCasesOpen](#outboundreorgcasesopen)). The last two refuse only bytes no node
was ever given: a payout whose bytes a node had, even once, is sent again
whatever the ledger says, since refusing public bytes stops no one else from
sending them. Each waits for a credit or the thaw, then sends; after 30 minutes
of such refusals the case parks under the same code
([OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)), so the payout holds its network's
nonce lane no longer than that.

## OutboundReorgCasesOpen {#outboundreorgcasesopen}

A payout's transaction the scanner had seen was orphaned by a chain
reorganisation. The case freezes the payout's accounts, the network's native
account among them, and while that account is frozen no payout on the network
is sent. A settled payout's debits are reversed until the case ends. A
sweep's or gas top-up's case freezes nothing and tells no merchant: the move
posted only what the chain moved, and the reorg reverses that. It ends by itself
when the transaction confirms again, with either outcome; one that never comes
back is ended with the door below, as a payout's is.

A case ends without you when its exact transaction confirms again, which also
restores a settled payout's debits. A re-inclusion with the same outcome counts,
at another height and at another fee too: the ledger then charges the fee that
block charged. So does one with the other outcome, and the payout takes it: a
confirmed payout re-included as failed becomes failed
(`protocol_execution_failed`), its principal and any account rent stay reversed,
the ledger charges the fee the failed inclusion burned, and the merchant
receives `payout.failed`; a failed payout re-included as succeeded becomes
confirmed, its principal and any rent are charged again, even where the
ledger's balance no longer covers them, and the merchant receives
`payout.confirmed`. On every chain the outcome is what the transaction
moved: a success that moved none of the payout's asset is a failure here too,
and one its token skimmed confirms beside its `transfer_shortfall` incident. A
failed payout back as a success whose transfer is anything else is refused
every cycle (`<Family> principal settlement requires exact canonical paired
transfer effects` for that transaction), its case open and the network frozen,
until you rule on it with `fiatless settle-payout` (see
[LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)); the next cycle settles it as ruled and ends the
case. A re-inclusion reorganised out again before it confirms leaves the case as it was. A Tron or Bitcoin payout
says `confirming` from the block that holds its transaction; once a reorg takes that block, its lane's next
settlement pass returns it to `broadcast`, unlinked, until that transaction or another it signed lands. On Tron,
Solana and XRPL it also ends when
the lane proves the send absent (its window closed and the scanner read every
block that could hold it): in that transaction the lane requeues the payout, or
fails it once its attempts are spent, and the case records the proof's code as
`superseded_reason_code`. On EVM the consumed-nonce door above fails the payout
and ends its case with it. The proof ends only an unsettled payout's case by
itself. A settled Tron payout whose transaction a reorg took after its window
closed can never land again, and its network's payouts wait behind the freeze
until you end its case with the door below, once the same proof holds: until
then the door refuses with "the settled Tron payout's transaction is out of
the chain but may still land" and changes nothing. The door fails a confirmed
payout as `failed_by_operator` and the merchant receives `payout.failed`
(the merchant pays the customer with a new payout); a payout that had failed on
chain stays failed. Nothing is sent. The reversal of its settlement stands, so
what the payout charged the ledger is the ledger's again, as it is still the
treasury's on chain, and the network's payouts go on. At Tron's default of
25 confirmations, above its solidification depth of 19, only a consensus
failure reorganises a settled payout: record it in the incident. A network
set below 19 can see it after an ordinary fork.

On Bitcoin every version a payout signs spends the same coins, and only the
version whose hash the payout records opens a case. A reorg that takes another
version, such as one whose send went unanswered before a dearer one was
accepted, opens nothing: the payout stays broadcast and settles by whichever
version lands. When another version lands and settles the payout, the recorded
one can never land, so the settlement ends the case, records
`bitcoin_other_version_confirmed` as its `superseded_reason_code` and thaws the
accounts.

On EVM the lane re-sends the payout's exact signed bytes itself, broadcast,
confirming, or settled with its case still open, while a healthy node does not
hold them, the treasury nonce is still unconsumed at the scanner's latest block
and the base fee is within the cap. Those bytes carry the same nonce, so they
can land at most once, and their confirmation resolves the case and thaws the
accounts. If another transaction took the nonce an unsettled payout is flagged
`nonce_consumed_elsewhere` and stays; treat that as an incident. A settled
payout is never flagged: its open case already names it.

A node can answer those sends with a refusal, for example `insufficient funds`
when the same reorg also took a sweep that funded the treasury. The
reconciliation task then logs "the node refused an evicted EVM withdrawal's
bytes" with the payout, the node's code and its reason, every cycle. It does not
fail for it and goes on to the next payout; only a node it cannot reach fails
the task. For a settled payout this alert is the page; nothing else pages for a
payout still broadcast, so find those with the query below. Remove the reason
(for insufficient funds, fund the treasury): the task's next send lands the
exact bytes, and they settle the payout or end its case. A broadcast or
confirming payout that must not be paid ends only once another transaction
takes its nonce: it is flagged `nonce_consumed_elsewhere` and the consumed-nonce
door above fails it. A settled payout whose nonce another transaction took has
no exit (the door below refuses it): record it in the incident
and escalate it to whoever owns the deployment's funds.

```sql
SELECT withdrawal.id, withdrawal.blockchain_id, withdrawal.status, intent.tx_hash, withdrawal.broadcast_at
  FROM withdrawals AS withdrawal
  JOIN signed_transaction_intents AS intent
    ON intent.withdrawal_id = withdrawal.id AND intent.tx_hash = withdrawal.tx_hash
 WHERE withdrawal.status IN ('broadcast', 'confirming')
   AND intent.protocol = 'evm'
   AND NOT EXISTS (SELECT 1 FROM chain_transactions AS landed
                    WHERE landed.blockchain_id = withdrawal.blockchain_id
                      AND landed.tx_hash = intent.tx_hash AND landed.state <> 'reverted')
 ORDER BY withdrawal.broadcast_at;
```

What nothing else closes, a Bitcoin payout's case while none of its versions
lands (no window to prove closed), or the case of a settled Tron payout whose transaction can land no more (above), you end with
the audited door. Before you run it on a settled Tron payout, look its transaction up on Tronscan or another explorer
that is not your node: the door takes your node's word that the transaction is gone, and fails a payout the merchant
then pays again. If any explorer shows it in a block, it paid: do not run the door, and replace your node.

```
fiatless supersede-reorg-case -case <id> -operator <name> -reason "<what you checked>"
```

It thaws the accounts only that case froze and leaves the payout what it holds,
so it still settles if its bytes land, except the settled Tron payout above,
which it fails, its audit row `withdrawal.failed_after_reorg` beside the case's.
The database refuses a settled payout's case (its reversed debits would become
spendable while its bytes can still land; only their reappearance ends it),
except that Tron payout's once it is proven absent and failed; it also refuses
a transaction back on chain and an EVM case whose nonce is not proven taken.

One settled case the door does end: the one whose transaction is back on chain
with the other outcome (failed where it had succeeded, or the reverse), for when
the confirmation lane reports an error for that transaction every cycle instead
of ending the case itself. The lane sets that transaction aside for the cycle,
even when the database refuses it only at commit, and confirms the network's
other transactions meanwhile. The door first re-debits what the reorg reversed,
so the payout keeps the status and the charges it settled with, then thaws the
network. No event tells the merchant: the payout's newest event stays
`payout.reorg_detected`, and `getPayout` shows the status it kept. The
chain now disagrees with that payout, so reconcile it by hand
before you close the incident: a payout that stays confirmed never reached the
customer, and one that stays failed did, although the ledger still counts its
amount as the ledger's.

Establish whether the transaction was re-included at a different height before
anything is re-broadcast. Signing one withdrawal twice is a double payout.

```sql
SELECT id, withdrawal_id, blockchain_id, tx_hash, former_withdrawal_status,
       created_at AS detected_at
  FROM outbound_canonical_reorg_cases
 WHERE status <> 'resolved'
 ORDER BY created_at;
```

## TreasuryNonceDrift {#treasurynoncedrift}

The node reports a treasury nonce pending above the next one the gateway
allocates (`evm_account_nonce_states.next_nonce`, 0 before the network's first
payout or top-up): the treasury key signed a transaction outside the gateway
that waits in the node's pool, or the provider answered a wrong pending count.
`fiatless_evm_treasury_nonce_drift{network_id}` is that pending nonce. A payout
signed above it could sit over a nonce nothing ever fills, and its live nonce
would stop every payout on the network, so the network's payouts wait,
unclaimed: no attempt is spent, `last_error` and the API's `waiting_reason` say
`treasury_nonce_drift`, and other networks go on. The payout lane refreshes the reading on every cycle while
payouts wait, and, while a point-in-time recovery is open, on every network whose scanner is current, where a drift
that no landed transaction explains holds the recovery
([Recovering after a restore](../run/backups-and-recovery.md#recovering-after-a-restore), step 4). The series goes once
the reading is 15 minutes old. For a
stale count at or below that next nonce (below), the series is the nonce the
confirmed block shows instead.

It ends without you, on a node that keeps state at the confirmed block (a full
node does). Once the outside transaction is mined, the lane reads the
treasury's nonce at the newest block below the deepest reorg the scanner
follows (see [OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)), on every cycle while
the payouts wait. A node that keeps state that deep (an archive node) answers
there and the payout adopts the nonce as soon as that answer equals the pending
count: it waits until the transaction is `EVM_MAX_REORG_DEPTH` + 1 blocks
deep (about 26 minutes on Ethereum, about a minute on BSC), and not at all for
an older one. A node without that state is asked at the block the confirmation
policy calls confirmed instead; its answer is kept in
`evm_nonce_consumption_proofs` and adopted once that block has sunk below that
depth while still canonical. Either adoption first reads the nonce at the
confirmed block too, and an answer there above the pending count holds the
payouts instead (below). The lane reads only while payouts wait, so on such a
node the first payout after an older outside transaction waits
`EVM_MAX_REORG_DEPTH` + 1 blocks less the confirmation count. On Ethereum, at
the default depth of 128, that is 65 blocks of 12 s, about 13 minutes, at the
approved mainnet count of 64, and 117 blocks, about 23 minutes, on Sepolia at
the testnet default of 12. This alert fires for it. A rewind that orphans that
block makes the lane read the nonce again. If the node drops the
transaction (pools evict an unmined one within hours) or the provider answers
correctly again, the payout is signed at the gateway's own next nonce. A node
that cannot answer at the confirmed block keeps the network held and the series
up, and every cycle fails with "read the EVM treasury nonce at the confirmed
block": fix or replace the provider.

A pending count below the nonce the node reports at the confirmed block, or at
a block an answer was kept at, is a stale answer, from a load-balanced backend
lagging behind the others, say. Signing at it would reuse a nonce the chain has
taken, so the payouts wait and the lane reads again every cycle, also when the
count equals an answer below the depth or a kept answer that has sunk, since
the confirmed block shows the nonce taken. With a count at or below the
gateway's next nonce, payouts are signed at that next nonce, so on every cycle
while payouts wait the lane first reads the nonce at the confirmed block once:
one `eth_getTransactionCount` a cycle, none while no payout waits. An answer there
above the next nonce shows that an outside transaction took it, and the
payouts wait the same way, the series at that answer; the answer is kept in
`evm_nonce_consumption_proofs`. While an answer kept there at a block still
canonical shows the next nonce taken, the payouts wait on it without that read,
and the preparation checks the kept answers once more under the cursor's lock:
one kept since the cycle's reads defers the payout as `rpc_estimate_failed`,
spending no attempt. On each cycle an answer read or kept shows the count, or
the next, taken, the lane logs "a stale EVM treasury
pending nonce, one the chain has already taken, holds its payouts back" with
`blockchain_id`, both nonces and the `block_position` of that answer. They go
out at the fresh count. If the series stays up, fix or replace the provider.

A kept answer stops counting once a lower one is read at a newer confirmed
block: nonces only grow, so the provider answered too high at the earlier block.
While a kept answer holds the payouts, each cycle on which the confirmed block
is newer than the kept answer's block reads the nonce there; an answer below
the kept one (an answer below the gateway's own landed nonces, or a 0 while its
next nonce is above 0, is no answer) retires every answer kept above it at an
older block into `evm_nonce_proof_retirements`, unless it is below the number of
transactions the treasury sent that the scanner recorded by that block: each of
those took a nonce. The lane logs "a lower EVM nonce
answer at a newer confirmed block retired the answers kept above it" with
`blockchain_id`, `address`, `account_nonce`, `block_position`, `retired`, the
`cause` and the `next_step`. A gas top-up's claim retires such an answer the
same way, with no payout waiting. Nothing reads a retired answer again: not
the payout or top-up holds, preparation's lock check, the consumed-nonce door,
the schema's release of an allocation or a gap fill. Nothing is deleted: the
retirement names the block, the answer and the provider that retired the kept
answer. So fixing or replacing a provider that answered too high ends the hold
on the first payout cycle or top-up claim once the confirmed block has moved
past the kept answer's block. The replacement must answer
`eth_getTransactionCount` at a block hash (EIP-1898); while that read fails or
answers no lower, the hold stays. A provider that answers too low, yet not
below those recorded transactions, retires a true answer the same way (history
the treasury made before the scanner followed it is not recorded): the payouts
then sign at the next nonce and the node refuses them (below).

```sql
SELECT proof.block_position, proof.nonce, proof.account_nonce, proof.provider,
       retired.block_position AS retired_position, retired.account_nonce AS retired_nonce
  FROM evm_nonce_consumption_proofs AS proof
  LEFT JOIN evm_nonce_proof_retirements AS retired ON retired.proof_id = proof.id
 WHERE proof.blockchain_id = '<network id>'
 ORDER BY proof.block_position DESC
 LIMIT 20;
```

Behind a stale count, two cases still sign at a nonce the chain has taken: the
transaction that took it mined after the confirmed block, which no read before
the send sees, or a count at or below the gateway's next nonce while the read
at the confirmed block fails and no kept answer shows that nonce taken. That
read is on every payout's path, so a failure does not hold the payouts. Whether
the node refuses it, does not finish it
within the read's timeout, or the scanner holds no block there yet (for about
the confirmation count of blocks after a fresh anchor), the lane signs at its
own next nonce as before. It logs "the EVM treasury nonce at the confirmed
block went unread, so payouts sign at the gateway's next nonce without that
check until it reads again" once per network and outage, with `blockchain_id`,
`next_nonce` and the `error` that says why, and "the EVM treasury nonce at the
confirmed block reads again" once it does. If that outage persists, fix or
replace the provider. An answer below the nonces the gateway's own
transactions in blocks up to that one had already taken counts as unread too,
and so does a 0 while the gateway's next nonce is above 0 and none of its own
transactions has landed at or below that block: a node may answer 0 for a
block it does not hold instead of refusing, `requireCanonical` notwithstanding
(ethrex does). On a new treasury, a payout signed before the first has
confirmed logs it once. The node refuses
such a send ("nonce too low"). Each lane logs the first refusal, from the
payout, top-up or deposit-address sends alike, as "the node refused an EVM
transaction as nonce too low: another transaction from the address took its
nonce, so nothing was sent" with `blockchain_id`, `address`, `nonce`,
`tx_hash`, the `cause` and the `next_step`, once per address until a send from
it is accepted ("the node accepts EVM transactions from the address again after
refusing one as nonce too low"), not once per resend. The
payout stays `signing` with an `ambiguous_broadcast` case, and nothing else is
signed for it; once the proof that another transaction took its nonce has sunk
below the depth, fail it through the consumed-nonce door (see
[OutboundReconciliationNeedsAnOperator](#outboundreconciliationneedsanoperator)).

A gas top-up is a withdrawal the treasury sends at that same next nonce,
claimed by the payout lane: a drift holds it as it holds a payout, it signs once
the drift is adopted or clears, and a due payout goes before a queued top-up.

```sql
SELECT blockchain_id, address, pending_nonce, next_nonce, observed_at
  FROM evm_treasury_nonce_drifts
 ORDER BY observed_at;
```

A transaction you did not send is an incident: the treasury key signed it.
Find it on the node (`eth_getTransactionCount` at `latest` and at `pending`,
`txpool_content`, or a block explorer). If it is a manual transfer of yours,
let it mine. If it must not mine, replace it from the treasury key at the same
nonce with a higher fee, a zero-value transfer to the treasury itself, and let
that mine instead. A wrong provider: fix or replace it.

## FailedPayoutLanded {#failedpayoutlanded}

A failed payout had its own transaction confirmed after all, on any network.
It failed on a proof that none of its transactions could land: on EVM networks
that another transaction took its nonce (`nonce_consumed_elsewhere`); on Tron,
XRPL and Solana that each one expired without landing; on Bitcoin that another
transaction spent its coins (`fail-spent-payout`). The treasury paid it while
the ledger had taken its holds back, so the ledger's balance
still counts that money, and paying the same payout again pays it twice. A
proof is taken and accepted only below the deepest reorg the scanner follows,
so this needs a deeper one (a halted chain recovered onto a branch that drops
what the proof read, or `EVM_MAX_REORG_DEPTH` raised past proofs taken
before), or a node that answered the proof wrongly. The confirmation lane
raises a `failed_payout_landed` treasury incident instead of skipping the
payout's own hash (`amount` is the principal, negative); nothing else moves.
Where no treasury wallet row can name the incident, it logs "a failed payout's
own transaction confirmed and no treasury wallet row names its incident" with
the payout instead. If it paid one of the install's own customer addresses,
its transaction's `transaction.confirmed` carries that address's credit alone,
as `getTransaction` does, and on EVM and Tron waits, with this incident, until
the payout has failed.

```sql
SELECT incident.id, incident.blockchain_id, landed.tx_hash, intent.withdrawal_id,
       incident.amount, incident.detected_at
  FROM treasury_incidents AS incident
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
  JOIN signed_transaction_intents AS intent
    ON intent.blockchain_id = landed.blockchain_id AND intent.tx_hash = landed.tx_hash
 WHERE incident.kind = 'failed_payout_landed' AND incident.acknowledged_at IS NULL;
```

The merchant received `payout.failed` and may have sent the payout again.
There is no in-app debit for this: escalate it to whoever owns the deployment's
funds, settle the amount with the merchant, then acknowledge the incident from
the console with what was done.

## TreasuryOutflowNotByTheGateway {#treasuryoutflownotbythegateway}

Money left a treasury in a transaction the gateway did not make
(`outside_outflow`), or a coin a Bitcoin payout had reserved was spent elsewhere
(`reserved_input_spent`): the treasury's key signed outside the gateway. It pages
at once. Find the transaction and decide as
[TreasuryIncidentsUnacknowledged](#treasuryincidentsunacknowledged) says; one you
cannot account for is a [compromise](../incidents/compromise.md#seed) until shown
otherwise.

## TreasuryIncidentsUnacknowledged {#treasuryincidentsunacknowledged}

Two rules point here. [TreasuryOutflowNotByTheGateway](#treasuryoutflownotbythegateway) pages: money left a
treasury in a transaction the gateway did not make (`outside_outflow`), or a
coin a Bitcoin payout had reserved was spent elsewhere
(`reserved_input_spent`). Either means the treasury's key signed outside the
gateway: a transfer of your own, a nonce gap fill's fee (see
[PayoutNotOnChain](#payoutnotonchain)), or someone else holding the key. On Tron
nothing else signals it. [TreasuryIncidentsUnacknowledged](#treasuryincidentsunacknowledged) is a ticket for
every other kind but `failed_payout_landed` (which has its own page): a fee
the chain charged past its hold (`fee_hold_overrun`), a Solana token account's
rent past its hold, after the cluster's rent rose between signing and landing
or a node under-reported it (`rent_hold_overrun`: compare the node's
`getMinimumBalanceForRentExemption` for 165 bytes with another node's, and
replace a node that answers less), or a token that delivered less than the treasury paid
(`transfer_shortfall`). Those payouts, sweeps and gas top-ups already settled at
what the chain shows.

```sql
SELECT incident.kind, network.name, network.network, landed.tx_hash, incident.amount, incident.detected_at
  FROM treasury_incidents AS incident
  JOIN blockchains AS network ON network.id = incident.blockchain_id
  JOIN chain_transactions AS landed ON landed.id = incident.chain_transaction_id
 WHERE incident.acknowledged_at IS NULL
 ORDER BY incident.detected_at;
```

Read each transaction on an explorer. A movement you cannot account for is a
key compromise until shown otherwise: stop payouts and sweeps on that network
and move what the treasury still holds. Then acknowledge each incident from the
console (Home, **Needs attention**; permission
`custom:treasury_incidents.acknowledge`) with what you found; the alert clears
once none of its kinds is open.

## LaneItemSetAside {#laneitemsetaside}

One lane item failed the same way five times in a row, so its lane set it aside
and went on with the items behind it. The lanes that do this, and what fails:

* `payout`: a payout, sweep or gas top-up whose claim the database refuses or
  that cannot load, or whose settlement the ledger keeps refusing;
* `reconciliation`: an EVM payout or sweep case whose claim or landed adoption
  keeps rolling back;
* `history`: a history job whose claim, completion or yield keeps
  rolling back.

A deposit wallet's asset set aside as `deposit_key_mismatch` under `sweep_item`
is set aside at once and pages as [DepositKeyDerivesAnotherAddress](sweeps.md#depositkeyderivesanotheraddress), not here.

Back-pressure never counts: a node that does not answer, a rate limit, a lost
lease, a claim another worker took first, a busy address lane, the scanner
behind the head, a policy change, a deadlock, a timeout, or a ledger short of
native for a sweep's fee ([SweepsWaitingForNativeFunds](sweeps.md#sweepswaitingfornativefunds)). Scanner blocks
are never set aside; a block that cannot be ingested halts its network instead
([ScannerHalted](scanners.md#scannerhalted)). A payout's recovery (adopting a landed send, proving a
send absent, requeueing a stranded signing) is not set aside either: it fails
the lane's every cycle ([LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)).

Nothing moved. No payout was failed or released, no wallet was swept and nothing
was credited: the item waits where it stopped (a payout keeps its status and its
holds), and a restart does not bring it back. A sweep wallet set aside is
left out of planning until it is returned.

```sql
SELECT id, lane, item_id, chain_asset_id, blockchain_id, failure_code,
       consecutive_failures, first_failed_at, quarantined_at
  FROM lane_item_quarantine
 WHERE quarantined_at IS NOT NULL
 ORDER BY quarantined_at;
```

`item_id` is the withdrawal (`payout`), the reconciliation case
(`reconciliation`: `outbound_reconciliation_cases`), the deposit wallet with its
asset (`sweep_item`) or the history job (`history`).
`failure_code` names the step, and for a database refusal its SQLSTATE and
constraint, never error text; the lane's `task_health.last_error` and its log
carry the rest. A `counting` row is a run still in progress, and a success
ends it.

Fix the cause first: for example `withdrawal_not_admitted_for_signing` (the
payout's asset is not enabled for withdrawals). A token that refuses one
address's transfer, or the treasury's, sets no wallet aside, and neither does
an issuer's freeze of a Solana token account: the planner answers it as a
verdict ([DepositsNotSwept](sweeps.md#depositsnotswept), items 5, 6 and 11). Then press **Retry** beside
the item under Needs attention on the console's Home page. The door needs
`lane_items.return`, records you in the audit trail first, and deletes the
case; the lane takes the item on its next claim, and five more failures the
same way set it aside again. Retry only returns an item to its lane: it never
pays, fails or releases anything by itself.

A payout that can never be paid, such as one of a token that will not be enabled
for withdrawals again, is failed instead: press **Fail payout…** beside it
(see [WithdrawalsNotLeavingTheQueue](#withdrawalsnotleavingthequeue), item 10). The other doors end their
item's case themselves, so it leaves the list and the alert clears: a ruling
(`settle-payout`), whose payout then settles on its next cycle, **Resolve** in
Cases, the consumed-nonce door, and **Fail payout…**.

## PayoutsNearTheDailyLimit {#payoutsnearthedailylimit}

The payouts of the last 24 hours that left without approval passed 85% of the
install's daily USD limit. Nothing is held yet: under **Auto within limits** the
payout that would pass the limit waits for approval, and the alert warns before
that happens. A merchant's payouts alone count, at the USD rate each was created
with, USDT and USDC at 1 USD; a sweep or a gas top-up never counts, and another
coin's payout with no fresh rate already waited for approval.

```sql
SELECT date_trunc('hour', created_at) AS hour, count(*), sum(usd_value)
  FROM withdrawals
 WHERE kind = 'payout' AND approval_reason IS NULL
   AND created_at > clock_timestamp() - interval '24 hours'
 GROUP BY 1 ORDER BY 1;
```

Expected volume: raise the daily limit on the console's **Payout approval**
page (`payout_limits.configure`). Unexpected volume, from one merchant key or
to new destinations, is the case the limit exists for: switch the mode to
**All manual** on that page, then rotate the key behind the payouts
(`requested_by` names it).

## ManyPayoutsWithoutApproval {#manypayoutswithoutapproval}

More than 40 payouts left without approval in the last hour; the shipped hourly
limit holds the 61st. Read the hour's payouts as above, by `requested_by` and
`destination_address`, and act as for [PayoutsNearTheDailyLimit](#payoutsnearthedailylimit).

## ManyPayoutDestinationsToday {#manypayoutdestinationstoday}

Payouts went to more than 200 different destination addresses today (UTC),
whether or not they waited for approval. A merchant paying many customers sees
this daily; a sudden jump is how a stolen key that splits its payouts below the
per-destination limit shows.

```sql
SELECT destination_address, count(*), sum(usd_value), min(created_at)
  FROM withdrawals
 WHERE kind = 'payout' AND created_at >= date_trunc('day', clock_timestamp(), 'UTC')
 GROUP BY 1 ORDER BY 4 DESC LIMIT 50;
```

## ApprovedPayoutsFarOverTheDailyLimit {#approvedpayoutsfaroverthedailylimit}

Operators approved more than ten times the daily USD limit today (UTC). Each
approval is a person's decision, so read who made them:

```sql
SELECT approved_by, count(*), sum(usd_value), min(approved_at), max(approved_at)
  FROM withdrawals
 WHERE kind = 'payout' AND approved_at >= date_trunc('day', clock_timestamp(), 'UTC')
 GROUP BY 1;
```

The audit log keeps each approval with its reason (`withdrawal.approved`). If
the approvals are not ones you expected, sign that account out on the console's
**Users** page and reset its second factor before anything else.

## OnePersonApprovesManyPayouts {#onepersonapprovesmanypayouts}

One console user approved 5 or more payouts in 10 minutes. A batch the finance
team agreed on looks like this; so does an account someone else is using. Read
the approvals as for [ApprovedPayoutsFarOverTheDailyLimit](#approvedpayoutsfaroverthedailylimit) and confirm them
with the person; an approval cannot be taken back once its payout is sent.

## PayoutWaitsForApproval {#payoutwaitsforapproval}

A payout has waited more than an hour for an operator's approval, from when it
was requested: the merchant's customer is still waiting.
`fiatless_payouts_awaiting_approval` counts the payouts that wait. Open the
console's **Payouts** page on **To approve** (Home's **Needs attention** links
to it), read why each one waits, and approve or reject it there. The alert
clears once none waits more than an hour.

## SecurityControlChanged {#securitycontrolchanged}

Someone changed a control that holds money back, in the last hour: the payout
approval or its limits, a price source, a webhook endpoint, an account or role,
an AI client's access, or a confirmation or fee policy. The `action` label
names which. Open the console's **Audit log**, find the change, and check that
a person you know made it for the reason it gives. If nobody did, sign that
account out on the **Users** page, reset its second factor, and put the
control back. The alert clears an hour after the change.
