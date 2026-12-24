---
title: "Why the money rules live in PostgreSQL"
---

# Why the money rules live in PostgreSQL

A design decision of Fiatless, kept with the reasons it was taken. [Architecture](index.md) shows where the rules sit.

## Context {#context}

Fiatless is a payment gateway that signs transactions. A wrong row can become a signed transfer, and a signed transfer
cannot be recalled.

The database has many writers: the merchant API, the background lanes, the command line, the operator console with a
database role of its own, and an operator's SQL during an incident. During a deploy, two releases of the binary write
at once. A rule that lives in one writer is absent from the others.

## Decision {#decision}

PostgreSQL holds the rules that must never be broken. Go does the work: it talks to nodes, builds and signs
transactions, and decides what to do next. The database refuses what must never happen, whoever asks.

In order of preference:

- **Declarative constraints**: unique keys, foreign keys and CHECKs. Only these hold under concurrency by themselves.
- **Triggers that guard state transitions.** A payout moves only along its lifecycle, and returns to the queue only on
  its family's proof that its signed transaction can never land. Ledger postings are never updated or deleted.
- **Triggers that guard money invariants under a lock.** A reservation checks the posted balance minus the open holds
  again while it holds the account's row.

## Alternatives considered {#alternatives}

**Rules only in Go.** The easiest to read, test and debug. Rejected because it covers one writer: the console, the
command line, a person's SQL and an older binary bypass it. A check in Go followed by a write also races with other
replicas unless the database locks anyway.

**Event sourcing.** An append-only log with balances as projections gives an audit trail and replay. It does not
refuse a bad command: "may this payout reserve funds" still needs one point where writers queue, and that gate must not
read a lagging projection. Fiatless keeps its useful parts: append-only postings, reversals instead of edits, and an
outbox written in the same transaction as the change it reports.

**A dedicated ledger database, such as TigerBeetle.** Strong at double-entry transfers with balance limits. But most
rules here guard signing state, not the ledger: nonces, signed transactions, broadcast attempts, leases and reorg
cases. Those would stay in PostgreSQL, and one transaction could no longer cover both a ledger entry and the evidence
behind it. It would also add a second stateful service to a product that installs as one container, and the limit here
is the chains, not ledger throughput.

## Consequences {#consequences}

The cost:

- A large body of SQL: at v1 the schema held about 190 functions, most of them PL/pgSQL, about 200 triggers and over
  500 named CHECK constraints. It is harder to read, debug and review than Go.
- A guard that is too strict stops valid traffic. Several past changes only loosened one, and not every refusal branch
  has a test yet ([Known debts](known-debts.md)).
- Not every trigger makes writers queue. Some re-read other rows without a lock and then refuse: that catches a wrong
  code path or a manual edit, not a race. Unique keys and row locks stop the races.

What it stops:

1. **A writer that skips the application.** The console, the command line or SQL typed by hand cannot move a payout to
   a state its evidence does not support, or rewrite a posted ledger entry.
2. **Double spending under concurrency.** Two payouts, or a payout and a sweep, each pass a balance check and together
   overdraw the account. The reservation is checked again under the account's lock, in the transaction that writes it.
3. **A recovery that races a signer.** A recovery pass decides "nothing was signed" on its snapshot while a signing
   commits underneath, and returns to the queue a payout that holds a live signed transaction. In the project's tests a
   lane with a transition trigger refused this; one without let it through, and then gained one.
4. **Duplicates from check-then-insert.** Parallel API calls create two payouts for one request, or give one address to
   two customers. A unique `external_id`, on each payout and per network on each customer address, closes these.
5. **Two sends from one address.** Two sends take the same nonce. Every send takes one database lock per sending
   address, and the schema allows one unfinished nonce allocation per address. A sweep is a withdrawal on the same
   lanes as a payout, so one rule about sending holds for both.

## How to read it {#how-to-read-it}

Versioned migrations hold the tables, indexes and constraints. Every function and view has a file of its own, with
the triggers that run the function, and each opens with three fields: the rule it holds, the mechanism that holds it (a
unique index, a row lock, an advisory lock, or a re-check without a lock), and what breaks without it. Its catalog
comment carries the same text, so `\df+` in `psql` shows it. A constraint's name says which rule a refused write broke.

## What follows {#what-follows}

- A rule with a single writer and no race may move to Go, with its tests. Re-checks without a lock are the first
  candidates.
- A new trigger is added only against a race or a second writer. Everything else is Go with a test.
