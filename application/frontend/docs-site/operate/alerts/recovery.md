---
title: "Recovery"
---

# Recovery

A restore that holds every payout, and a network whose seed derives another treasury.

## RecoveryHoldOpen {#recoveryholdopen}

A point-in-time recovery is open. The api opens one by itself when it starts on
a database that is not the one it recorded at its last start (a point-in-time
restore, a restored dump, a promoted standby, a move to another server by dump
and restore), and an operator opens one with `fiatless recovery-begin` after
any other restore. Until an operator accepts it, no payout, sweep or new
deposit address goes out on any network; scanning, crediting and the API run.
Nothing clears it by itself.

`fiatless recovery-status` shows what the restored database did not know and
the command for each step. Follow [Recovering after a
restore](../run/backups-and-recovery.md#recovering-after-a-restore), then
[Accepting a recovery](../run/backups-and-recovery.md#accepting-a-recovery).

## TreasuryBindingHalted {#treasurybindinghalted}

At a start, a network's seed, passphrase or Bitcoin address type derived another
treasury than the one bound at its first start. That network alone is halted:
it keeps scanning and crediting the customer addresses it issued, issues no new
one, and pays and sweeps nothing. Every other network runs, and `/readyz` stays
`ready` while its `money_lanes` check names the network to an `admin:metrics`
key ([Before anything else](index.md#before-anything-else)). The console shows a
red banner on Home and on the network's page with the bound treasury and the
one this seed derives.

Do not edit the binding. Restore the seed that derives the bound treasury and
recreate the api, or, when the current seed is the one to keep, start the
network over from the banner: [A start on another seed halts the
network](../security/custody.md#a-start-on-another-seed-halts-the-network).
