# Definitions

Every function and view of the schema, one file each, with every trigger in the file of the function it runs,
which `fiatless migrate` applies after the versioned migrations (CONTRIBUTING.md, "The schema"). This page holds the
conventions the files follow, why some functions carry planner settings, and the design debt a reader of the schema
should know about.

## The header

Each function, view and trigger opens with three fields, and its `COMMENT ON` carries the same text into the
catalog, so `\df+`, `\d+` and the file say one thing (`internal/guards/definition_headers_test.go` fails when they
differ):

```sql
-- Rule: what holds once this object exists.
-- Mechanism: how it holds, starting with one word from the list below.
-- Without it: what breaks.
```

A long field continues on lines that start with `--   `. A trigger's header is its function's, with the table its
rule applies to where one function serves several tables.

| Mechanism | Meaning |
|---|---|
| unique index | a unique index or constraint decides it; the function names or emulates it |
| row lock | it locks the rows it decides on (`FOR UPDATE`, `FOR SHARE`), so two writers of them serialize |
| advisory lock | it takes a transaction advisory lock on a key every writer of the rule computes alike |
| table lock | it locks whole tables for the statement |
| re-check only | it reads other rows and refuses, and serializes nothing: two concurrent writers can each pass it, so it narrows a window and a lock or index elsewhere closes it, or the rule tolerates the race |
| kept total | it keeps a total or a queue in step with its source rows, in the transaction that writes them |
| console | it tells the console about a change |
| stamp | it writes a value the database owns onto the row |
| reject | it refuses a kind of write outright |
| read only | a helper that answers a question for the checks that call it |

## Names

A function's name starts with what it does:

| Verb | What the function does |
|---|---|
| `validate_` | checks a row as it is written: before the insert (`validate_new_` when it judges the new row alone), or the rows written together at commit |
| `protect_` | checks an update or a delete of a row that exists |
| `guard_` | checks a row's whole life in one function: its insert, its updates and its deletion |
| `reject_` | refuses a kind of write outright |
| `assert_` | checks rows together after the statement or at commit, as a deferred constraint trigger does |
| `lock_`, `acquire_` | takes the lock that serializes the writers of one key |
| `allocate_`, `assign_`, `stamp_`, `name_`, `order_`, `append_` | writes a value the database owns: a nonce, a generation, a time, a link, an order, an event |
| `count_`, `uncount_`, `recount_`, `post_`, `owe_`, `settle_`, `forget_`, `queue_`, `requeue_`, `refresh_` | keeps a total or a queue: adds, removes, rebuilds, or follows a change of what it sums |
| `notify_` | tells the console |
| `hold_`, `purge_`, `rebind_` | an operator door or its gate: holds new work during a recovery, starts a network over, moves its treasury |

A helper is named for the answer it returns (`withdrawal_transfer_movement`, `payout_held_by`, `posting_root`), and
one family's rule lives in a function named after the family (`bitcoin_payout_paid_by`,
`evm_withdrawal_fee_sender_proved`), which shared code calls by name from one dispatch point (CONTRIBUTING.md,
"Family rules in shared money code").

A trigger is named `<table>_<verb>_<what>`, or `<table>_<rule>` where its function's name already says the verb
(`ledger_postings_append_only`, `withdrawals_identity_lifecycle_guard`). PostgreSQL fires a table's triggers of one
timing, level and event in name order, so renaming a trigger can reorder it among the table's others: keep the
order, or show the two orders agree.

## Triggers

A trigger lives in the file of the function it runs, after the function, each with its own header and
`COMMENT ON TRIGGER`. It is made with `CREATE OR REPLACE TRIGGER`, so a changed file replaces it in place, in the
transaction that replaces its function: no trigger is missing while the file runs, and none is touched while its
file is unchanged. PostgreSQL cannot replace a constraint trigger, so its file drops it on the line before its
`CREATE CONSTRAINT TRIGGER`, in that same transaction. The transaction locks each trigger's table in turn, so a
writer that holds one and asks for another can deadlock it: PostgreSQL rolls the file back whole, and
`fiatless migrate` runs it again, up to three attempts in all.

A function's file is the home of every trigger that runs the function: `fiatless migrate` drops a trigger that runs
one of the schema's functions when no file makes it any more, and refuses a file that makes a trigger running
another function, or one it cannot read: it reads `CREATE OR REPLACE TRIGGER <name> ... ON public.<table>` and
`CREATE CONSTRAINT TRIGGER <name> ... ON public.<table>`, each starting a line. A trigger on a built-in function,
such as `suppress_redundant_updates_trigger`, has no file of ours to live in: it goes in the versioned migration
that adds it, with its table's constraints. The schema has none.

## One search path

Every function sets `search_path TO 'pg_catalog', 'public'`, `pg_catalog` first so no object in `public` can stand
in for a built-in, and names every table, view and function of the schema `public.<name>`, so a session's or a
temporary object cannot either. A SQL function written to be inlined, such as `effect_address_spelling`, sets
none, since a `SET` clause stops the planner inlining it, and calls only built-ins. Bodies are quoted `$$`.

## Planner settings

Twelve tables are kept totals: `chain_address_balances`, `ledger_account_balances`, `treasury_posted_balances`,
`wallet_movements`, `wallet_activity`, `unswept_deposit_credits`, `unsettled_payout_landings`,
`unlinked_sweep_landings`, `late_work_transactions`, `late_work_addresses`, `webhook_delivery_totals` and
`pending_own_spend_verdicts`. Their triggers write them in the transaction that writes the rows they sum, so a reader
takes a balance or a queue by key instead of summing the history, and the console, the custody checks and the sweep
planner stay fast at airdrop scale. `pending_own_spend_verdicts` alone is written from Go: the canonical writer's last
statement of a batch keeps each pending transaction's verdicts, and five functions (`forget_pending_own_spends` and the
four trigger functions that call it) drop a row whose inputs change. A missing row costs `customer_payments` time,
never a wrong row.

Those triggers, and the readers that take kept rows by key, run inside the statements that write a block's
thousands of rows, and three planner behaviours made them slow without the settings they carry:

- **JIT off** (53 functions). On a block's thousands of rows the planner compiled each statement's plan, on every
  statement, which cost more than the statement.
- **Sequential scans off** (45 functions, each also with JIT off). A session keeps a statement's first plan. Made
  while a table was small, that plan scanned the whole table once per row as it grew: an airdrop of 10,000
  payments went from 7 s to 65 s. With sequential scans off, the first plan reads by key.
- **`OFFSET 0` fences** (23 function bodies and 6 views). On stale statistics, a lookup joined to its network
  picked an index that leads with the network and read every row of the network once per row looked up. The fence
  makes the subquery look up by its own key first.

One column carries a statistics pin: `deposit_wallets.blockchain_id` has `n_distinct = 1`. Statistics taken over a
few wallets called the network column unique, and each key check then read the network's every wallet; a network
is never that selective.

The plan shapes are pinned by the scale tests that call `testutil.Budget` (`.github/ci/budget-tests.sh` runs them
alone), which pass on PostgreSQL 19 with these settings. A setting is dropped only when those tests pass without
it. A function whose header says it runs with JIT or sequential scans off points here.

## Known design debt

- **Bitcoin consolidations keep their own tables.** Every other family's sweep is a withdrawal of kind `sweep` and
  rides the payout pipeline. A Bitcoin consolidation spends many deposit coins into the treasury in one
  transaction, so it keeps `bitcoin_sweep_runs`, `bitcoin_sweep_intents`, `bitcoin_sweep_broadcast_attempts` and
  `bitcoin_sweep_transaction_links` beside the payout's `bitcoin_transaction_intents` and
  `outbound_broadcast_attempts`. What holds across the two: a coin is held by one reservation at a time
  (`bitcoin_utxos.reserved_by_reservation_id`, checked by `validate_bitcoin_utxo_reservation_network`), a
  reservation that signed bytes is released only once they can no longer land
  (`reject_release_of_signed_bitcoin_reservation`), and both lanes' landed transactions meet in one queue
  (`refresh_landings`). Merging them needs a withdrawal with many sources.
- **Kept totals are kept by about 49 functions on 59 triggers.** A writer cannot skip them, and after every
  database test the suite checks each kept total against the sum of its history (`testutil.CheckCustodyTotals`).
  Replacing the mechanism, rather than tuning its plans, is debt.
- **Large functions.** `protect_outbound_canonical_reorg_case` (about 190 lines),
  `validate_new_xrpl_transaction_intent`, `validate_new_bitcoin_transaction_intent` and
  `protect_withdrawal_identity_and_lifecycle` (about 130 to 150 each) hold every arm of one lifecycle in one
  function. The ledger posting guard was split by source and role behind `validate_ledger_posting_reference`;
  these were not.
- **Re-check-only rules.** A header whose mechanism is `re-check only` names a rule that two concurrent writers can
  both pass. Each such rule relies on a lock, a unique index or the lane's lease elsewhere, or on the race being
  harmless; a new rule says which in its header.
