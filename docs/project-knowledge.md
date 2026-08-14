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
| Data model | `application/backend/internal/models/models.go`, `application/backend/migrations/1_networks_assets_projects_wallets.up.sql`, `application/backend/migrations/2_canonical_chain_history_discovery.up.sql` |
| Repositories | `application/backend/internal/repositories/repositories.go` |
| Tasks/sweeping | `application/backend/internal/tasks/task.go` (`Schedule`, `Task`); tasks themselves are built by each chain in `internal/app/chains/` and by the per-chain `internal/chainsync/*/runtime` packages |
| Wallet history sync | `application/backend/internal/historybackfill/` (worker, repository, activation); per-chain sources under `internal/historybackfill/{bitcoin,evm,solana,tron,xrpl}`; clients `application/backend/pkg/services/{esplora,etherscan,tronscan}` |
| Admin app | `application/frontend/admin-app/index.ts` |
| Deployment | `application/deploy/Dockerfile`, `application/deploy/supervisord.conf` |
| Security/refactor rationale | `docs/adr/` (ADRs 0001–0012), `docs/V1-DEFINITION-OF-DONE.md` |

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
- Wallet history sync (`internal/historybackfill`) is a required lane, not an
  optional extra, and the indexer behind it is a **discovery** source only: it
  answers which transactions or blocks an address appears in, and the node then
  supplies every value that reaches the ledger. Allocating a deposit wallet
  enqueues its history job, so a pre-funded address gets its history without a
  block rescan. A chain with no configured history source leaves every wallet
  at `deposit_wallets.history_sync_status = 'pending'` forever, and every
  candidate-selection query in the sweep lane requires `completed` — so that
  chain sweeps nothing, silently. Jobs that exhaust their attempts become
  `dead`, which is terminal. API keys come from the environment only.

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
