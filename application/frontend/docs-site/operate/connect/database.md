---
title: "Database"
---

# Database

The PostgreSQL that holds the ledger: what it must provide, your options, and how to check it.

It must be PostgreSQL 19 or later. `fiatless migrate` refuses an older server before it changes anything, and the api
refuses to start on one; both name the release they found: `needs PostgreSQL 19 or newer, got <version>` (SQLSTATE
`0A000`).

## What it keeps of each chain {#blocks-it-keeps}

The scanner stores every block it reads, and keeps it only while something may need it. Each network keeps:

- its newest blocks: twice the deepest rewind its scanner follows plus the confirmations it waits for, never fewer
  than 256 (`EVM_MAX_REORG_DEPTH`, `TRON_CANONICAL_MAX_REORG_DEPTH`, `BITCOIN_CANONICAL_MAX_REORG_DEPTH` and
  `SOLANA_CANONICAL_MAX_REORG_DEPTH` set the rewinds);
- every block from its safe and finalized tags up;
- its oldest block;
- each older block a stored transaction, event, coin, payout proof or balance reading names.

A task per network deletes the other blocks every 10 minutes, 5,000 a statement with a pause between, so the first
run on a database that kept every block holds no long lock. Nothing is deleted while a recovery hold is open.
`fiatless_chain_blocks`, `fiatless_chain_blocks_referenced` and `fiatless_chain_blocks_window` show what each network
holds. PostgreSQL reuses the space the deleted blocks leave; `VACUUM (FULL) chain_blocks` in a maintenance window gives
it back to the disk, and locks the table while it runs.
