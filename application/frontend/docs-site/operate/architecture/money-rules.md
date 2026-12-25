---
title: "Why the money rules live in PostgreSQL"
---

# Why the money rules live in PostgreSQL

A wrong row can become a signed transfer, and a signed transfer cannot be recalled. Many writers reach the database: the
API, the lanes, the command line, the console, and an operator's SQL during an incident. A rule that lives in one of
them does not hold for the others.

## The decision {#decision}

PostgreSQL refuses what must never happen, whoever asks. Go does the work: it talks to nodes, signs, and decides what to
do next. The database uses, in this order:

1. **Unique keys, foreign keys and CHECKs.** They hold under concurrency by themselves.
2. **Triggers that guard a payout's states.** It returns to the queue only with proof that its signed transaction can
   never land. A ledger posting is never changed or deleted.
3. **Triggers that guard money under a lock.** A reservation checks the balance again while it holds the account's row.

## What it stops {#consequences}

- **A write that skips the application.** SQL typed by hand cannot settle a payout without evidence, or rewrite the
  ledger.
- **Double spending.** Two payouts that each pass a balance check cannot together overdraw the account.
- **A payout signed twice.** A recovery cannot return a payout to the queue while its signature commits.
- **Duplicates.** Two parallel calls cannot create two payouts for one `external_id`, or give one address to two
  customers.
- **Two sends with one nonce.** Every send takes one lock per sending address.

## What it costs {#costs}

A large body of SQL, which is harder to read and debug than Go. A rule that is too strict stops valid traffic, and has
to be loosened by a migration.

## What we did not choose {#alternatives}

- **Rules only in Go:** they hold for one writer, and a check followed by a write races with the other replicas.
- **Event sourcing:** it records what happened, but does not refuse a bad command.
- **A separate ledger database:** most rules here guard signatures and nonces, not the ledger, and one transaction could
  no longer cover both.

## How to read the rules {#how-to-read-it}

Each function and trigger opens with its rule, how it holds it, and what breaks without it: `\df+` in `psql` shows the
same text. A refused write names the constraint it broke.

A new trigger is added only against a race or a second writer. Everything else is Go, with a test.
