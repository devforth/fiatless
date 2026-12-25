---
title: "Deposits"
---

# Deposits

Customer addresses whose balance on chain disagrees with the ledger, and balance checks that fall behind.

## DepositGapsOpen {#depositgapsopen}

The deposit reconciliation (`deposit-reconciliation-<network id>`, every
minute) reads each active deposit wallet whose history is `completed` on chain,
every active asset of its network, through the client the
family already reads with: EVM at the scanner's finalized block (it waits while
the scanner is more than 32 blocks behind), Tron's solidified state, Bitcoin's
Esplora confirmed balance, Solana at finalized commitment, XRPL at the validated
ledger, where an account never funded reads 0. Every
wallet is read at least daily, again 15 minutes after anything is recorded at
it, and each cycle reads at most twice its daily share. A cycle reads the
wallets due longest first and, inside a wallet, the assets read longest ago
first; one cut short keeps what it read and the next resumes there, so a wallet
with more assets than a cycle reads is read over several
([DepositBalanceChecksBehind](#depositbalancechecksbehind) says how far behind the checks are). On Tron read cheaply
the reads also wait for their share of the plan's credits, so near a free
plan's volume a wallet is read later; see [Small plans](../connect/tron.md#small-plans).
Measured with 10,000
quiet wallets on a network with one token enabled: the first day reads each wallet twice (40,000 node
calls), every later day once (20,000 calls, about 14 a minute), and no cycle
reads more than 24 wallets (48 calls). A cycle that reads anything adds two head
reads on Tron and Bitcoin and one or two ledger reads on XRPL.
A reading is compared only once a second one agrees with it, nothing was
recorded at the address between them, the scanner holds the block as deep as
the network's confirmation policy, nothing at or below it waits on a
confirmation, and the wallet's history walk is complete. Then the chain is
compared with what the ledger counts there at that block: the confirmed
movements that name the wallet, and its credited gaps. Tron and Bitcoin answer
for a window of blocks rather than one, so a wallet there that moves every few
minutes is compared only once it rests.

More on chain than in the ledger is a `deposit_gap` incident: money a customer
sent that no decoder recorded, such as a beacon-chain withdrawal or a block's
fee-recipient payout to the address, which no trace shows, a token paid to the
address before you added the token, or a shape nobody has seen yet. It is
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
a new reading) and `payout_off_chain` (a reorg took a confirmed payout of the asset
off the chain: wait until it lands again,
[PayoutOffChain](payouts.md#payoutoffchain)).

It also refuses with `unnamed_spend_at_address` when a confirmed spend at the
address at or below the gap's block names no wallet, so the ledger never
debited it. The refusal names the
transaction. Do not credit the gap. No lane of ours made that spend, so a key
outside this install signs for the address (a reused seed's other holder):
treat it as [LedgerAboveChain](#ledgerabovechain) does. The gap stays open, a ticket, until an
engineer posts the adjustment that matches what the address holds. A payment
that names no wallet never offsets such a spend, since
a reorg can take it. Before the address's history floor its earlier life nets
instead: the door refuses only when, in movements that name no wallet, that
life spent more than it received, and names the shortfall.

The next sweep of the wallet moves the whole balance, credited part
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
A recorded spend can cause it too, when it names no wallet and the ledger never
debited it, such as one a key outside Fiatless signed from our own leftover.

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
once its history is walked and the asset is enabled, a minute
after its first reading, 15 minutes after a movement there or a failed read,
and a day after any other reading. It reads 0 while every check waits its time.

Each check reads one asset of one address: one node call, and on Tron and
Bitcoin a cycle that reads anything adds two head reads. A cycle reads at most
twice its daily share of the wallets, so after you create many addresses at
once, or enable a token, the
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
