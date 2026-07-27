# Fiatless Project Knowledge Index

Last updated: 2026-07-22

This repository is a Go crypto payment gateway plus an AdminForth operator
console. The current working tree is mid-refactor toward a single
`cmd/fiatless` backend, chain modules under `internal/app/chains`, a shared
PostgreSQL data model, and AdminForth BFF endpoints for operator workflows.

## Architecture Entry Points

| Area | Start here |
|---|---|
| Backend composition | `application/backend/cmd/fiatless/main.go`, `application/backend/internal/app/app.go` |
| HTTP runtime | `application/backend/internal/server/router.go`, `application/backend/internal/server/server.go` |
| Chain modules | `application/backend/internal/app/chains/chain.go` and sibling chain files |
| Routes | `application/backend/internal/routes/*/routes.go` |
| Data model | `application/backend/internal/models/models.go`, `application/backend/migrations/1_create_tables.up.sql`, `application/backend/migrations/2_create_wallet_sync_cursors.up.sql` |
| Repositories | `application/backend/internal/repositories/repositories.go` |
| Tasks/sweeping | `application/backend/internal/tasks/task.go`, `application/backend/internal/tasks/factory.go` |
| Wallet history sync | `application/backend/internal/walletsync/walletsync.go` (engine + `Source`); per-chain sources under `internal/walletsync/{evm,tron}`; clients `application/backend/pkg/services/{etherscan,tronscan}` |
| Admin app | `application/frontend/admin-app/index.ts` |
| Deployment | `application/deploy/Dockerfile`, `application/deploy/supervisord.conf` |
| Security/refactor rationale | `application/backend/AUDIT.md`, `application/backend/CLEANUP_PLAN.md`, `application/backend/COIN_ENTITY_REFACTOR_PLAN.md` |

## Core Invariants

- Chain support is opt-in by env config. A chain with no mnemonic is skipped for
  routes and tasks.
- `Chain` means logical blockchain family; `Blockchain` means concrete network.
- `Coin` means logical asset; `Token` means a coin deployment on a concrete
  blockchain network.
- Balances are derived from signed `transactions.amount` rows by address and
  token. External withdrawals should debit the source address; internal sweeps
  should use double-entry rows.
- Wallet address index allocation must go through the atomic
  `WalletMetaRepository.IncrementLastIndex`.
- Recurring background tasks should be scheduled through `tasks.Schedule`, which
  applies timeout, panic recovery, and singleton rescheduling.
- Wallet history sync (`internal/walletsync`) is additive to the RPC scanners
  and never writes the ledger directly: a per-chain `Source` yields normalized
  `Movement`s and the engine persists them through the idempotent
  `TransactionRepository.CreateTransaction`, so scanner/sync overlap is safe.
  Sources must emit wallet addresses in the exact ledger form the scanner uses
  (EIP-55 for EVM, base58 for Tron) or balances would double-count. Cursor
  advancement is forward-only and only after a window fully persists; provider
  errors land on `wallet_sync_cursors.last_error` without advancing. Enable per
  family with `EVM_WALLET_SYNC_ENABLED` / `TRON_WALLET_SYNC_ENABLED`; API keys
  come from env only. Creating a wallet schedules a one-time backfill task so a
  pre-funded address gets its history without a block rescan.

## Current Verification

Run the Docker-backed backend suite serially across packages. The test harness
starts one PostgreSQL container per package, so default package parallelism can
exhaust local Docker networking and produce false connection failures:

```bash
cd application/backend
go test -p 1 ./... -count=1
```

## Known Documentation Gaps

- The top-level `README.md` still reflects older env names such as
  `*_WALLET_SEED_PHRASE`; current chain modules use `*_WALLET_MNEMONIC`.
- The deploy Dockerfile still references old processor binaries and should be
  aligned with `cmd/fiatless` before image builds are trusted.
- GitNexus should be refreshed with `npx gitnexus analyze` after the current
  large WIP refactor lands.

## External Wiki

The persistent Obsidian wiki now has a `Fiatless/` tree covering:

- Overview
- Backend Architecture
- Data Model and Ledger
- Chain Modules and Wallets
- Background Tasks and Sweeping
- AdminForth Console
- Configuration and Runtime
- Architecture Review and Technical Debt
