---
title: "Ledger totals"
---

# Ledger totals

The totals the ledger keeps beside its history, checked against that history.

## KeptTotalDrifted {#kepttotaldrifted}

The alert names a kept total and a network, where it differs from the history it sums. Payouts and Home read the kept
total, so either could be wrong until it is repaired, and nothing repairs it by itself. Only a write past the schema's
triggers does this, such as a restore of only some tables.

1. Run the total's check and save the rows it lists: `ledger_account_balances` under
   [Check the ledger's balances](payouts.md#check-ledger-balances), the others under
   [Check the kept totals](lanes.md#check-kept-totals).
2. Report the rows, then rebuild the totals as that section says, `ledger_account_balances` before `treasury_posted` if
   both are named. The alert clears at the next pass, within 15 minutes.

## KeptTotalsUnchecked {#kepttotalsunchecked}

For over an hour no pass has compared every kept total with its history, or none has finished since the replica started.
Each replica runs one every 15 minutes. Nothing is known to be wrong, but a difference would go unseen, and with it the
page of [KeptTotalDrifted](#kepttotaldrifted).

1. Read the api's log at ERROR. `a kept total could not be compared with its history` names the total (`kept`), the
   network and the error. `the kept totals check reads only the first networks` means there are more than 125 networks: a
   pass reads the first 125 only, so it is never complete.
2. A timeout means the database is too slow: each comparison has two minutes. Find what holds it with the query under
   [A Bitcoin UTXO ingestion run cut by its deadline](lanes.md#a-bitcoin-utxo-ingestion-run-cut-by-its-deadline), and
   relieve it.
3. Until a pass finishes, run the checks by hand: `ledger_account_balances` under
   [Check the ledger's balances](payouts.md#check-ledger-balances), the others under
   [Check the kept totals](lanes.md#check-kept-totals).

The alert clears once a pass finishes.
