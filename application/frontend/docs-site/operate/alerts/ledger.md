---
title: "Ledger totals"
---

# Ledger totals

The totals the ledger keeps beside its history, checked against that history.

## KeptTotalDrifted {#kepttotaldrifted}

A total the triggers keep differs from the history it sums, on the network the
alert names. `fiatless_kept_totals_drifted{kept,network_id}` counts the rows that
differ, per kept table: `ledger_account_balances` (what the payout gates,
the reservations and the sweeps' fee gate may spend), `chain_address_balances`,
`treasury_posted_balances`, `unsettled_payout_landings`,
`unlinked_sweep_landings`, `wallet_movements` and `unswept_deposit_credits` (a
deposit the history owes a sweep that the list misses). It counts the Wallets
list's dates, `wallet_activity`, too, which alert on their own:
[WalletActivityDrifted](#walletactivitydrifted). Each replica compares
them every 15 minutes, one network per statement, beside the scrape. Only a
write past the schema's triggers parts them (a table whose triggers were
disabled, a restore of only some tables), and nothing repairs it by itself:
until it is repaired, the payout gates and Home read the kept figure, not the
history.

Run the table's check (the account balances under
[WithdrawalsNotLeavingTheQueue](payouts.md#withdrawalsnotleavingthequeue), item 12; the others under [A custody evaluation run cut by its
deadline](lanes.md#a-custody-evaluation-run-cut-by-its-deadline), and the deposit credits under
[DepositsNotSwept](sweeps.md#depositsnotswept)), save the rows it lists, report them, and rebuild the
totals as each section says. The series reads 0 at the next pass after the
repair.

## WalletActivityDrifted {#walletactivitydrifted}

The date the Wallets list sorts a wallet by differs from its movements, on the
network the alert names: `fiatless_kept_totals_drifted{kept="wallet_activity"}`
counts the wallets. No payout gate, balance or Home figure reads it, so it is a
ticket. A write past the schema's triggers parts it, as does a movement an older
release wrote while the upgrade that added it ran. Run the check of the wallets'
last activity under [A custody evaluation run cut by its
deadline](lanes.md#a-custody-evaluation-run-cut-by-its-deadline), save the rows
it lists, and rebuild as that section says. The series reads 0 at the next pass.

## KeptTotalsUnchecked {#kepttotalsunchecked}

No pass has compared every kept total of every network with its history for an
hour, or none has finished since the replica started
(`fiatless_kept_totals_checked_seconds` is -1). A comparison that runs past its
two minutes, or that the database refuses, leaves the pass incomplete; the log
says which at ERROR, "a kept total could not be compared with its history",
with `kept`, `network_id` and the error. So does a deployment of more than 62
networks: a pass reads only the first 62 by id, and logs "the kept totals check
reads only the first networks". A drift there would go unseen. Relieve
the database (the query in [A custody evaluation run cut by its
deadline](lanes.md#a-custody-evaluation-run-cut-by-its-deadline) shows what holds the rows), or run that table's check by hand.
