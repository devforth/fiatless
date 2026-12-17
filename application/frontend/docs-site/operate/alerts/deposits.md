---
title: "Deposits"
---

# Deposits

Customer addresses whose balance on chain disagrees with the ledger, balance checks that fall behind, and deposits
nobody requested.

## DepositGapsOpen {#depositgapsopen}

The deposit reconciliation (`deposit-reconciliation-<network id>`, every
minute) reads each active deposit wallet whose history is `completed` on chain,
the native asset and every token the wallet requested, through the client the
family already reads with: EVM at the scanner's finalized block (it waits while
the scanner is more than 32 blocks behind), Tron's solidified state, Bitcoin's
Esplora confirmed balance, Solana at finalized commitment, XRPL at the validated
ledger, where an account never funded reads 0. Money of an asset the wallet
did not request is no gap here (such a token is not read, and such native
agrees with the ledger's sum): it raises [UnrequestedArrivalsOpen](#unrequestedarrivalsopen). Every
wallet is read at least daily, again 15 minutes after anything is recorded at
it, and each cycle reads at most twice its daily share. A cycle reads the
wallets due longest first and, inside a wallet, the assets read longest ago
first; one cut short keeps what it read and the next resumes there, so a wallet
with more assets than a cycle reads is read over several
([DepositBalanceChecksBehind](#depositbalancechecksbehind) says how far behind the checks are). On Tron read cheaply
the reads also wait for their share of the plan's credits, so near a free
plan's volume a wallet is read later; see [Small plans](../connect/tron.md#small-plans).
Measured with 10,000
quiet wallets holding the
native asset and a token: the first day reads each wallet twice (40,000 node
calls), every later day once (20,000 calls, about 14 a minute), and no cycle
reads more than 24 wallets (48 calls). A cycle that reads anything adds two head
reads on Tron and Bitcoin and one or two ledger reads on XRPL.
A reading is compared only once a second one agrees with it, nothing was
recorded at the address between them, the scanner holds the block as deep as
the network's confirmation policy, nothing at or below it waits on a
confirmation, and the wallet's history walk is complete. Then the chain is
compared with the ledger's confirmed balance at that block
(`wallet_asset_balances`' sum, credited gaps included). Tron and Bitcoin answer
for a window of blocks rather than one, so a wallet there that moves every few
minutes is compared only once it rests.

More on chain than in the ledger is a `deposit_gap` incident: money a customer
sent that no decoder recorded, such as a beacon-chain withdrawal or a block's
fee-recipient payout to the address, which no trace shows, or a shape nobody
has seen yet. It is
safe where it is. One incident per wallet and asset follows the latest
comparison and resolves itself when the two agree again. Nothing is credited
automatically. The console lists them under Blockchain, Deposit gaps:

```sql
SELECT gap.id, gap.kind, deposit.external_id, gap.chain_asset_id, gap.position, gap.block_hash,
       gap.chain_balance, gap.ledger_balance, gap.delta, gap.detected_at, gap.last_seen_at
  FROM deposit_gap_incidents AS gap
  JOIN deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
 WHERE gap.status = 'open'
 ORDER BY gap.detected_at;
```

Find the transaction on an explorer, then credit the gap from its page
(Credit, with a reason and, if you found it, the transaction hash). The door
needs `custom:deposit_gaps.credit`, which no seeded role holds
(`security_admin` has it through `*`); you type the amount back. It
credits exactly the delta you saw as an `operator_adjustment` posting, records
your name, the block, the delta and the hash, closes the incident as
`credited`, and sends the merchant `wallet.deposit_credited`. A second call
returns the first credit. It refuses with `gap_changed` (the gap, or the ledger
at its block, moved since the comparison, as when a history walk recorded the
deposit, or is about to: the wallet's history is being walked, or a movement at
or below the block is still confirming; review the gap after the next
comparison), `gap_not_open`, `ledger_above_chain`, `reading_orphaned` (wait for
a new reading) and `account_frozen` (a reorg froze the asset's account: resolve
that case first).

It also refuses with `unnamed_spend_at_address` when a confirmed spend at the
address at or below the gap's block names no wallet, so the ledger never
debited it: the gap is the chain less every recorded movement, and crediting
it would make the ledger count that money as still held. The refusal names the
transaction. Do not credit the gap. No lane of ours made that spend, so a key
outside this install signs for the address (a reused seed's other holder):
treat it as [LedgerAboveChain](#ledgerabovechain) does. The gap stays open, a ticket, until an
engineer posts the adjustment that matches what the address holds. A payment
that names no wallet (an unrequested arrival) never offsets such a spend, since
a reorg can take it. Before the address's history floor its earlier life nets
instead: the door refuses only when, in movements that name no wallet, that
life spent more than it received, and names the shortfall.

Crediting money of an asset the wallet did not request (the native coin at a
token-only address) also requests the asset for the address, as accepting an
arrival does: later payments of it there are the customer's like any requested
asset's, and a token sweep's fee paid from the credited coin is counted against
it. The next sweep of the wallet moves the whole balance, credited part
included, on EVM, Tron, Solana and XRPL, once the planner reads the wallet again
([DepositsNotSwept](sweeps.md#depositsnotswept), item 3). Bitcoin's
consolidation spends only coins its UTXO set recorded, and a coin no decoder
recorded is not in it: a credited Bitcoin gap stays at the deposit address, where
the chain and the ledger agree. To move it, spend it to the treasury with the
address's key (the mnemonic at the wallet's `derivation_path`); the scanner
records the spend at the deposit address, and the treasury's Count credits what
arrived there.

If a decoder later records the money you credited, the ledger counts it twice
and the next comparison raises [LedgerAboveChain](#ledgerabovechain) for the credited amount.

## LedgerAboveChain {#ledgerabovechain}

The ledger counts more at a customer address than the chain holds at the same
block, after two agreeing readings. Payouts could spend money the ledger does
not hold, so this pages, and there is no button: nothing is debited or
credited by itself. Causes, most likely first: a credited gap a decoder later
recorded too (the delta equals that credit; its `credit_tx_hash` names the
transaction), money that left the address in a transaction no decoder
recorded, a reorg the ledger kept, or a node answering state from the past.
The comparison also weighs what the ledger itself counts there (effects naming
the wallet, already posted or a sweep's, and credited gaps): when
that is above the chain while every recorded effect agrees with it, a spend at
the address names no wallet the ledger debits, such as one a key outside
Fiatless signed from our own leftover. `ledger_balance` is then what the
ledger counts.

Compare the address's recorded transactions with an explorer:

```sql
SELECT gap.deposit_wallet_id, gap.chain_asset_id, gap.position, gap.chain_balance, gap.ledger_balance, gap.delta,
       credit.credit_tx_hash, credit.closed_at AS credited_at
  FROM deposit_gap_incidents AS gap
  LEFT JOIN deposit_gap_incidents AS credit
    ON credit.deposit_wallet_id = gap.deposit_wallet_id AND credit.chain_asset_id = gap.chain_asset_id
   AND credit.status = 'credited'
 WHERE gap.kind = 'ledger_above_chain' AND gap.status = 'open';

SELECT tx_hash, state, wallet_amount, block_position
  FROM wallet_transactions
 WHERE wallet_id = (SELECT wallet_id FROM deposit_wallets WHERE id = '<deposit wallet id>')
   AND chain_asset_id = '<asset id>'
 ORDER BY block_position;
```

Do not credit or count anything to make it go away. A credit whose transaction
a decoder records later, named by its `credit_tx_hash` for the whole amount, is
reversed by itself as that transaction posts. When the delta is exactly a credit
the ledger counts again any other way, reverse it with
`fiatless reverse-gap-credit -incident <alarm> -credit <credited gap> -amount <delta>
-operator <you> -reason <what you checked>`. Either way the merchant receives
`wallet.deposit_credit_reversed` with the credit's `credit_id`. Any other double
count stands until an engineer posts the reversing adjustment; until then the
treasury's own reading still bounds every payout. Money that left without a recorded
transaction means a key outside Fiatless signed for the address: treat it as an
incident. The alarm resolves itself once the chain and the ledger agree.

## DepositReconciliationReadsFailing {#depositreconciliationreadsfailing}

Some deposit wallets' last on-chain read failed. A refused wallet is retried
after 15 minutes behind every other wallet due, so the lane keeps succeeding
and the alert is the only sign that those wallets are never compared. The
task's last error names the wallet and the node's answer:

```sql
SELECT left(last_error, 400) FROM task_health WHERE task_name LIKE 'deposit-reconciliation-%';

SELECT failure.deposit_wallet_id, deposit.address, failure.failed_at
  FROM deposit_balance_read_failures AS failure
  JOIN deposit_wallets AS deposit ON deposit.id = failure.deposit_wallet_id
 WHERE failure.failed_at IS NOT NULL;
```

A token whose `balanceOf` reverts for an address, a node that cannot serve
state at the scanner's finalized block, or an address the node rejects are
the usual causes. Fix the node or the asset; the wallet is compared again on
its next successful read.

## DepositBalanceChecksBehind {#depositbalancechecksbehind}

A customer address's balance check has waited more than 6 hours past its time,
while every cycle succeeds. A gap there, and a `ledger_above_chain`, shows that
much later; on Tron read cheaply so does TRX a contract sent the address.
`fiatless_deposit_balance_check_oldest_due_seconds{network_id}` is how long the
check due longest on each network has waited: an asset of an address is due
once its history is walked and the asset is listed and accepted there, a minute
after its first reading, 15 minutes after a movement there or a failed read,
and a day after any other reading. It reads 0 while every check waits its time.

Each check reads one asset of one address: one node call, and on Tron and
Bitcoin a cycle that reads anything adds two head reads. A cycle reads at most
twice its daily share of the wallets, so after you create many addresses at
once, or list a token that every address accepting all assets now takes, the
oldest check waits until the cycles reach it: 10,000 new addresses take about
7 hours to read once. On Tron read cheaply the checks also wait for their share
of the plan's credits, which pays about two reads a cycle while the scanner
spends all of its own ([Small plans](../connect/tron.md#small-plans)). The
alert clears as the checks catch up.

If it does not clear, or no address was added:

```sql
SELECT task_name, state, last_success_at, left(last_error, 400)
  FROM task_health WHERE task_name LIKE 'deposit-reconciliation-%';
```

A network left out at startup (`/readyz` names it to an `admin:metrics` key) keeps its addresses due
while nothing reads them. A task whose runs fail raises
[LaneFailingEveryCycle](lanes.md#lanefailingeverycycle) as well. One that
succeeds while this alert fires reads too little for its addresses: a node
slower than the cycle, or a Tron plan whose credits the scanner takes. Move
the network to a faster node or a larger plan.

## UnrequestedArrivalsOpen {#unrequestedarrivalsopen}

Money of an active asset its wallet did not request arrived at a customer
address: USDC at a USDT invoice, ether or TRX at a token-only address, a token
at a native-only one. Only assets the address accepts are credited automatically, so
the ledger counts none of it and the merchant hears nothing. The incident
counts what arrived, not what is still there: an address that lived before
this install allocated it (a reused seed) may have spent it before its history
floor, and a spend that no lane of ours made takes it too. `accept` never
leaves the ledger counting more at the address than the address still holds,
even beside a spend the scanner writes while it runs: a write of the asset at
the address in flight when the accept starts commits first and is counted, and
one that reaches the address meanwhile waits for the accept and names the
customer's wallet.
The confirmation worker raises one incident per address and asset when such a
payment confirms, follows it as more arrives, and closes it as `resolved` when
a reorg takes what arrived.
Transfers from the install's own wallets never count, so a gas top-up and what
it leaves behind raise nothing; a zero-value transfer records nothing to count.
`fiatless_unrequested_arrivals_open{network_id}` counts the open incidents.

Every deposit reconciliation cycle (`deposit-reconciliation-<network>`, once a
minute, before its balance reads) also opens any incident that is missing and
follows any that is stale, whatever changed: a token paid while it was admitted
but not yet enabled (raised once enabling makes it active), an asset made
active again by hand, an address paid before its deposit wallet was active, a
reorg while the asset was quarantined, or anything that changed while the
backend was down (the first walk after a start). An asset that is not active
raises nothing until it is. A failing cycle names the error in `task_health`
(`SELECT left(last_error, 400) FROM task_health WHERE task_name LIKE
'deposit-reconciliation-%'`). This pass walks the network's transactions in
hash order and follows each payment whose share at a customer address drifted.
It stops at half the cycle, so the balance reads still run, and the next cycle
resumes where it stopped: a walk of 300,000 transactions took 12 s on a test
host (2026-11-12), so a network with millions of transactions takes several
cycles to walk, while the confirmation worker keeps each incident current as
payments confirm. Two errors name this section:

- `the unrequested-arrival pass did not finish inside half the cycle`: the
  cycle could not read even one chunk of transactions. Usually another
  session holds a customer address's lock (look for long `advisory` locks in
  `pg_locks`); the next cycle reads a smaller chunk. If it repeats for an
  hour, keep the error for the engineers.
- `an incident counted in full did not finish inside half the pass`: an
  incident whose payments' shares do not add up to it (opened before version
  124, or followed by an older replica during a rolling deploy) is too large
  to count in a quarter of a minute. The walk passes over that address
  meanwhile, and each payment the worker confirms there waits for the same
  count. Run `ANALYZE;`; if the error stays, keep it for the engineers.

```sql
-- The 20 oldest open incidents; OFFSET 20 shows the next ones.
SELECT incident.id, deposit.external_id, incident.deposit_wallet_id, incident.chain_asset_id,
       trim_scale(incident.amount) AS amount,
       unrequested_arrival_review(incident.deposit_wallet_id, incident.chain_asset_id) AS review,
       incident.detected_at
  FROM unrequested_arrival_incidents AS incident
  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
 WHERE incident.status = 'open'
 ORDER BY incident.detected_at, incident.id
 LIMIT 20;

SELECT arrival.tx_hash, arrival.block_position, arrival.amount,
       dismissal.chain_effect_id IS NOT NULL AS dismissed
  FROM unrequested_arrivals AS arrival
  LEFT JOIN unrequested_arrival_dismissals AS dismissal ON dismissal.chain_effect_id = arrival.chain_effect_id
 WHERE arrival.deposit_wallet_id = '<deposit wallet id>' AND arrival.chain_asset_id = '<asset id>'
 ORDER BY arrival.block_position;

-- What the address holds of the asset now, and where its history floor is.
SELECT trim_scale(balance.confirmed_amount) AS held, deposit.history_floor_position, deposit.history_sync_status
  FROM deposit_wallets AS deposit
  LEFT JOIN wallet_asset_balances AS balance
    ON balance.wallet_id = deposit.wallet_id AND balance.chain_asset_id = '<asset id>'
 WHERE deposit.id = '<deposit wallet id>';
```

Ask the merchant, then decide in the console. The **Arrivals** tab of Cases
lists each payment with arrivals undecided at customer addresses, and the
payment's on-chain record (Canonical Transactions, the transaction's page)
shows the same review. **Decide arrival** shows, per asset, the open
incidents holding an undecided arrival of the payment, what is undecided at
those addresses, and its review; choose Accept or Dismiss and give a reason.
It takes `custom:unrequested_arrivals.decide`; no seeded role but
`security_admin` holds it. Each review reads every payment at its addresses
whole, so one wide payment (an airdrop) costs as much as it has transfers.

One payment to many customer addresses (an airdrop, a multi-send) opens one
incident per address, and one decision takes them all. The payments behind the
open incidents, the widest first:

```sql
-- The payments behind the open incidents, the widest first. Each incident's
-- effects and their events are read by index (the OFFSET 0 subqueries), whatever
-- the statistics say.
SELECT event.chain_transaction_id, effect.chain_asset_id, count(DISTINCT incident.id) AS incidents
  FROM unrequested_arrival_incidents AS incident
  JOIN deposit_wallets AS deposit ON deposit.id = incident.deposit_wallet_id
 CROSS JOIN LATERAL (
       SELECT CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END AS address
         FROM chain_runtime_identities AS runtime WHERE runtime.blockchain_id = deposit.blockchain_id) AS spelled
 CROSS JOIN LATERAL (
       SELECT effect.event_id, effect.blockchain_id, effect.chain_asset_id FROM chain_effects AS effect
        WHERE effect.chain_asset_id = incident.chain_asset_id AND effect.address = spelled.address
          AND effect.blockchain_id = deposit.blockchain_id AND effect.wallet_id IS NULL
          AND effect.kind = 'balance_delta' AND effect.amount > 0
       OFFSET 0) AS effect
 CROSS JOIN LATERAL (
       SELECT event.chain_transaction_id FROM chain_events AS event
        WHERE event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
       OFFSET 0) AS event
 WHERE incident.status = 'open'
 GROUP BY 1, 2
 ORDER BY 3 DESC;
```

The door decides every one of those incidents, all of them or none: any
refusal below at any address refuses the whole decision, names the first
customer refused and how many are, and changes nothing. An incident there
that also holds another payment's arrivals (`shared` counts them) is decided
whole, those arrivals included. It decides exactly what the review showed or
nothing: if what is undecided at those addresses is anything else when it
runs (a payment confirmed after you looked, a reorg took one, or one left and
another of the same amount arrived), it refuses with `arrival_changed` and
changes nothing. Review the payment again, ask again if the difference
matters, and decide again. An accept refuses the same way, without figures,
when a payment reached one of the addresses while it waited and a write or a
confirmation of it is still running: it never waits for one there, so neither
it nor the scanner is cut as a deadlock victim. Decide again. A repeat returns
the first decision. The audit row is `unrequested_arrival.payment_accepted` or
`.payment_dismissed` on the transaction, beside the console's
`admin_console.unrequested_arrivals.decide` naming you, and every incident it
decided points at it.

Accepting takes one PostgreSQL lock for the asset and one per address,
dismissing one per address; past 1,000 addresses either call locks the
incidents table instead, as a confirmation does, and every network's
confirmations wait for it to commit. The lock table holds about
`max_locks_per_transaction` times `max_connections` locks, shared by every
session; a call that finds it full is refused with
`arrivals_exceed_lock_table` and changes nothing. Find who holds the locks and
raise `max_locks_per_transaction` (it takes a PostgreSQL restart) as
[A lane failing with out of shared memory](../troubleshooting.md#out-of-shared-memory)
shows, then decide again.
Both decisions read each address a payment paid, and every payment at those
addresses, by index, whatever the statistics
say, and so do the confirmation runs that count the arrivals and post an
accepted payment: no `ANALYZE;` is needed first. On a test database
(2026-11-10), with statistics older than the payments, a payment to 16,000
addresses took 0.5 s to review, 1.6 s to dismiss and 3.5 s to accept; five
payments to the same 10,000 addresses took 1.4 s to review and 6 s to accept,
and the next Tron confirmation run posted all 50,000 credits in 18 s. Each
further payment at the same addresses adds to every figure. Before this
release an accept beside a second payment took minutes, and the confirmation
runs never posted the five payments' credits: each was cut at its lease.
Whether our own wallet sent a payment is read from that payment's own
transfers, whatever the token's history at other addresses, and stored when
the payment confirms: the review and the
console's payment pages read it by key. Twenty payments to the
same 10,000 addresses, beside a million of the token's transfers elsewhere,
took 4.5 to 7 s to review and 24 to 48 s to accept on loaded test hosts
(2026-11-10 and 11), most of it naming the 200,000 arrivals. An accept's time
grows with the arrivals it names, so the console's accept names at most
100,000: past that it is refused with `arrivals_exceed_console`
and changes nothing. Keep those incidents open for the engineers: an accept
that large holds the addresses' naming locks for minutes, and a payment the
scanner writes to one of them waits for it.

`accept` credits it to the customer as a payment. The asset joins the
address's `assets` (`getWallet` shows it), the wallet is named on each
payment the second query above lists and on the address's life before its
history floor (below), and the confirmation worker posts each transaction once
and sends the merchant `transaction.confirmed` naming the customer, as for any
requested asset. The install's own transfers there since it allocated the
address (gas top-ups, a token leg's fee, a leftover swept back, a payout to it)
are left as they were: the accept neither credits them nor adds them to the
customer's `/transactions?wallet_id=` or `?type=payment`.
From the planner's next pass the address's sweeps take it like any requested
asset, once its history is `completed`, an asset the address had already
requested included: the accept moves its balance (see [DepositsNotSwept](sweeps.md#depositsnotswept),
item 3). Accepting credits every confirmed
payment of that asset there, including what was dismissed before, so its
amount can be more than the one you passed. A payment still confirming when
you accept names no wallet and opens a new incident when it confirms: accept
that one too. One the scanner writes while the accept runs waits for it and
names the customer's wallet, as for any requested asset.

Below the address's history floor (the third query) lies its life before this
install allocated it: a reused seed's earlier install, or an earlier owner.
A requested asset posts that life whole, and so does an accept: what the
address received there, what it spent and the fees it paid, an earlier
install's top-ups included. The decision's amount is therefore the arrivals
net of that earlier life, and can be less than the one you passed: 10 TRX in,
then 8 out with a 0.001 fee, before the floor (as on a reused test-stack
address) credits 1.999 for an incident of 10. The door refuses, changing nothing:

- `arrival_not_in_custody` when nothing of what arrived is left (it all left
  before the floor), and when the ledger would then count more of the asset at
  the address than the address holds confirmed. It names both figures, and any
  money leaving in a transaction still confirming. Do not accept it. Find where
  the money went (a spend that no lane of ours made from an address this
  install allocated means someone else holds its key) and dismiss the arrival;
  if a transaction was still confirming, look again once it confirms.
- `arrival_history_incomplete` while the address's history is not `completed`,
  whether or not the walk has read anything before the floor yet: it may still
  read a spend there. Accept once `fiatless history` shows it completed; a
  failed one needs `fiatless history-resume -wallet <deposit wallet id>` first.
  It refuses the same way while a movement before the floor is still
  confirming, naming its transaction; look again once it confirms.

`dismiss` closes the incident with your reason, for dust such as an
address-poisoning transfer, and credits nothing. Whatever of it is still at the
address stays there; only what arrives later opens a new incident. A dismissal
covers the payments it saw, one by one (`unrequested_arrival_dismissals`): if a reorg
takes one, it stops counting, so it never hides money that arrives later; if
the chain includes that same payment again, it is still dismissed (one the
scanner re-reads as different events opens a new incident instead). To return
money to its sender, accept it instead and pay it out: a dismissed incident
cannot be accepted, and its money is credited only when you accept a later
arrival of that asset there.

The door refuses with `arrival_not_open` once nothing of the payment is open;
when nothing undecided is left at an address (a reorg took it), it closes that
incident as `resolved` and the alert clears. It refuses
`asset_not_depositable` for an asset whose deposits are off at an address that
did not request it, as a token enabled for payouts alone is: turn its
**Deposits** switch on in the Assets panel of the network's page
([Turning a token off](../run/tokens.md#turning-a-token-off)), then accept
again; or dismiss the arrivals. Deposits on also let merchants request the
asset for new addresses; the switch records your name and reason in
`audit_events` (`chain_asset.capability`).
