# Architecture

A map of the code for a developer: what runs, which package owns each step of a deposit and a payout, the tables they
write, the rules that hold everywhere, and where to start reading. The operators' view of the same system, the
[glossary](application/frontend/docs-site/operate/architecture/index.md#glossary) of its words, and the decision
[why the money rules live in PostgreSQL](application/frontend/docs-site/operate/architecture/money-rules.md) are in the
docs site.

## What runs

| Process | Entry | What it is |
|---|---|---|
| The api | `fiatless` with no arguments: `cmd/fiatless`, composed in `internal/app` | The merchant API, a scanner per network, the lanes that confirm, pay out and sweep, the webhook sender. It holds the seeds. |
| The schema | `fiatless migrate`: `internal/migrate` | Applies `migrations/`: the versioned migrations, then the definitions (functions, views and their triggers). |
| Operator commands | `fiatless <command>`: `internal/ops` | Audited actions, such as failing a payout or accepting a recovery. `fiatless help` lists them. |
| The console | `application/frontend/admin-app` | AdminForth on Node, with Vue pages. It reads the database as its own role and asks the api, with its key, for every change that moves money. |
| The docs site | `application/frontend/docs-site` | VitePress. The API, event, settings, CLI, alert and metrics pages are generated from the code's contracts. |

The Go module is `application/backend`; the paths below are relative to it. `internal/app` is the composition root:
`internal/app/chains` composes each family's scanner and lanes from the settings, and nothing else names a concrete
chain.

## Packages by area

| Area | Packages |
|---|---|
| HTTP | `internal/server` (router, `/readyz`, `/metrics`), `internal/routes/publicapi` (the merchant API), the other `internal/routes/*` (the console's operator routes), `internal/apiauth`, `internal/apperr` |
| Reading chains | `internal/chainsync/scan` (the chain-neutral live lane), `internal/chainsync/<family>` (each family's decoder and runtime), `internal/chainsync/canonical` (stores events and effects), `internal/chainsync/provisioning`, the node clients in `internal/blockchains/*` and `internal/services/*` |
| History | `internal/historybackfill` and one package per family under it |
| Confirmations and the ledger | `internal/confirmationworker`, `internal/confirmations`, `internal/ledger` |
| Checks against the chain | `internal/depositrecon`, `internal/treasurycustody`, `internal/treasuryreaders` |
| Payouts and sweeps | `internal/outbound` (the lane core), `internal/evmoutbound`, `internal/tronoutbound`, `internal/bitcoinoutbound`, `internal/solanaoutbound`, `internal/xrploutbound`, `internal/bitcoinutxo`, `internal/sweeps` (policies, pricing, the planner), `internal/withdrawaldestination`, `internal/quarantine` |
| Keys | `internal/wallets/*`, `internal/wallet` (BIP-32, BIP-39, SLIP-0010) |
| Webhooks | `internal/webhooks` (the outbox and signed deliveries), `internal/webhooks/destination` |
| Operators | `internal/ops` |
| Prices | `internal/rates` (USD reference prices, never a payment quote) |
| The schema | `migrations/`, `internal/migrate`, `internal/sqlfrag` (SQL fragments several packages embed) |
| Shared stores | `internal/repositories` (the merchant API's store and the catalog's), `internal/models` |
| Repository checks | `internal/guards` (pins over the source tree, the release workflow and the schema's catalog) |

## One deposit

1. `createWallet` (`internal/routes/publicapi`) derives the next address of the network's seed and path
   (`internal/wallets/*`) and writes `deposit_wallets`. `internal/historybackfill` then reads the address's earlier
   history (`history_backfill_jobs`); only an address nothing used before is swept automatically.
2. `internal/chainsync/scan` reads each block from the network's node into `chain_blocks`, moves its place in
   `chain_sync_checkpoints`, and hands the block to the family's decoder, which turns what it pays to the install's
   addresses into events and effects. `internal/chainsync/canonical` writes them to `chain_transactions`,
   `chain_events` and `chain_effects`.
3. `internal/confirmationworker` counts each transaction's confirmations against `confirmation_policies`. At the policy
   it posts to `ledger_postings`, once, and writes `outbox_events` in the same transaction. A reorg reverses the
   postings.
4. `internal/webhooks` fans each outbox event out to `webhook_deliveries` and sends them, signed, until the merchant's
   endpoint takes them.
5. `internal/depositrecon` compares each address's balance on chain with the ledger; a difference becomes a row in
   `deposit_gap_incidents` for an operator.

## One payout

1. `createPayout` writes `withdrawals` with `kind = 'payout'`, keyed by its `external_id`; the approval settings in
   `payout_approval_settings` may hold it for a person.
2. The family's lane, `internal/outbound` with its family package, claims the row under a lease, reserves its amount
   (`withdrawal_reservations`, refused past the posted balance), takes what only one send may use
   (`evm_nonce_allocations`, `bitcoin_utxo_reservations`), records the signed transaction in
   `signed_transaction_intents`, and only then broadcasts it (`outbound_broadcast_attempts`).
3. Once the scanner has seen the transaction at the network's depth, the lane's settlement posts it to the ledger. A
   trigger announces each status the payout reaches as a `payout.*` event, in the transaction that writes it. A reorg
   changes no settled payout: on EVM and Bitcoin the lane sends the same bytes again until they land
   (`outbound.OffChain`). A send whose fate cannot be proven opens `outbound_reconciliation_cases` for an operator.
4. A sweep is the same: `internal/sweeps` queues `withdrawals` of kind `sweep`, with a `gas_top_up` first when the
   address cannot pay its fee, under `chain_sweep_policies`, and the same lanes send them. Bitcoin consolidates its
   coins in runs of its own (`bitcoin_sweep_runs`, `internal/bitcoinoutbound`).

## Rules that hold everywhere

- **Money.** A deposit is posted exactly once, nothing is credited that the install does not hold, nothing is sent
  twice, and no nonce or sequence is used twice. The schema enforces these against every writer, with unique keys, row
  locks and triggers; each function, view and trigger opens with the rule it holds, its mechanism and what breaks
  without it.
- **Families.** A rule for one family enters shared money code only through a named dispatch point, and
  `internal/guards` pins every family literal in shared code ([CONTRIBUTING.md](CONTRIBUTING.md#family-rules-in-shared-money-code)).
- **SQL lives with its step.** Each package writes the SQL of the step it owns, beside its Go; a refusal Go acts on
  carries a constraint name and its SQLSTATE, never a matched message.
- **One code path for every network.** Mainnet and testnet run the same code; `MODE` changes defaults and which
  networks exist, not the rules. The node transport rule is the one exception.

## Where to start reading

1. `cmd/fiatless/main.go`, then `internal/app/app.go`: what starts, in what order.
2. `internal/chainsync/scan`, then one family's decoder under `internal/chainsync/`: how a block becomes events.
3. `internal/confirmationworker/processor.go`: how a confirmation becomes a ledger posting and an event.
4. `internal/outbound`, then `internal/evmoutbound`: how a payout is claimed, signed and settled.
5. `migrations/definitions/README.md` and the header of any definition file: the rules the database holds.

[CONTRIBUTING.md](CONTRIBUTING.md) says how to build, test and change it.
