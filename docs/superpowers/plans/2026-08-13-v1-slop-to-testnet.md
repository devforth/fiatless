# Fiatless v1: Slop Removal → Gap Closure → Testnet Proof

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Remove the dead second-generation code that makes testnet run different code than mainnet, close the v1 gaps that remain, then prove all five chains end-to-end on public testnets with real funds.

**Architecture:** The repository carries two complete ingestion generations. The *canonical* generation (`internal/chainsync/**`, `internal/historybackfill/**`) is the v1 system and is default-OFF. The *legacy* generation (`internal/tasks/{bitcoin,ethereum,solana,tron}`, `internal/walletsync/**`) is default-ON and is what any testnet run exercises today. Phase 0 deletes the legacy generation so canonical becomes the only path, and collapses the per-chain duplication in `internal/evmsweep` onto the `ProtocolProfile` seam that already exists. Phase 1 closes the DoD's remaining G3–G9 items against that smaller surface. Phase 2 builds one live-chain acceptance harness on EVM/Sepolia and replicates it to the other four families.

**Tech Stack:** Go 1.26.5 · PostgreSQL 18 (testcontainers) · golang-migrate v4.18.3 · gorm · gocron · Docker Compose · AdminForth (Vue/TS)

**Spec:** `docs/V1-DEFINITION-OF-DONE.md` (in-repo, authoritative; mirrored in Obsidian at `Fiatless/Plans/V1 Definition of Done.md`)

---

## Context — why this plan exists

The user's framing was "a lot of code and it still isn't implemented." The measured reality is more specific, and it changes what to do:

**Everything is implemented and wired.** All 20 lanes exist — `canonical-{bitcoin,evm,solana,tron,xrpl}-{live,confirmation,watchdog,history,withdrawal,sweep}` are all registered task names. The DoD's own counter agrees: *missing functional lanes 0/20*. The build is clean, `go vet` is clean, and the full backend suite runs **68 packages, 0 failures, exit 0** (measured 2026-08-13 at `-p 4`; the §6 gate specifies `-p 1`). The 2026-07-27 audit put it best: *"the hard parts were built and tested in isolation; the last wire — a constructor call, a flag write, a seeder line — was not run."*

**What is actually wrong is a fork in the road.** `internal/app/chains/evm.go:83` states the design: canonical mode *"replaces (never runs alongside) the legacy EVMBlocks + WalletSync tasks."* All five `*_CANONICAL_ENABLED` flags default `false`. `internal/app/chains/canonical_task_coverage.go:85-120` spells out the consequence: with canonical off, EVM/Tron/Solana fall back to legacy ingestion *"whose accounting v1's money safeguards do not cover"*, and **Bitcoin and XRPL schedule nothing at all** — *"a silently idle chain looks exactly like a healthy one."*

That fork is what makes Phase 2 impossible today: **a testnet run would exercise code mainnet never runs.** Deleting the legacy generation is not cleanup for its own sake — it is the precondition for the testnet soak to mean anything.

**Three independent measurements agree the legacy generation is dead weight:**

| Evidence | Finding |
|---|---|
| `go list` import graph | `walletsync/{bitcoin,solana,xrpl}` have **zero importers** — not reachable from `cmd/fiatless` at all |
| `deadcode ./...` | 40 of 120 unreachable functions are in exactly those three packages |
| Obsidian audit 2026-07-27 | *"`walletsync/{bitcoin,solana,xrpl}` (~1,600 unit-tested lines) are not in the production binary's dependency closure at all"* — recorded, never actioned |

The `EVM Sweeping v1 Implementation Plan` already sanctions the removal, under "Existing code: reuse versus retire" — *"Remove after the replacement is accepted, or leave unreachable until the final cleanup migration."* Half of that has happened: `internal/tasks/ethereum/sweeping.go` is gone. `blocks.go` and the three sibling chains were left unreachable, and the final cleanup never came.

**Two premises were tested and rejected**, and the plan reflects that rather than the original guess:

- *"The 40k test lines in `internal/repositories` are slop"* — **false.** That package's code under test is not its 3,701 Go lines but `migrations/*.up.sql`: **20,886 lines of SQL** holding 140 plpgsql functions, 169 triggers and 739 CHECK constraints. Real ratio 1.65:1. The money invariants live in the database, so tests that drive Postgres and assert a constraint fired are behavior tests. Realistic deletion ceiling there is ~4%, and the higher-value work is tightening assertions, not deleting them.
- *"`deadcode` output is a deletion list"* — **dangerous.** It flags `TableName()` methods (called by gorm via reflection) and `internal/evmoutbound/redaction.go` (`String`/`GoString`/`MarshalJSON` that return `{redacted}` — a log-leak control for signed transaction bytes, invoked reflectively by `fmt`/`encoding/json`). Deleting either breaks schema mapping or silently starts logging signing material.

**Decisions taken by the owner for this plan:** collapse all five `evmsweep` duplication groups safest-first; prove one chain fully then replicate; start with EVM/Sepolia.

---

## Global Constraints

Copied verbatim or near-verbatim from `docs/V1-DEFINITION-OF-DONE.md` §3 and from hard-won session history. Every task's requirements implicitly include this section.

1. **Branch `refactor`. Never push.** One accepted unit per commit. Stage explicit paths — `git add docs/...` has twice carried an unnoticed spec rewrite into a commit.
2. **`git checkout <file>` DESTROYS uncommitted work.** Revert an experiment by copying a backup back, never with git. Most of this repo's working tree has been untracked at times.
3. **Never commit during a verifier/mutation run** — the tree may hold a deliberate mutant. Two were committed in one minute once.
4. **Migrations 1–9 are frozen.** `migrations/CHECKSUMS.txt` covers exactly those files. Any new migration starts at **version 10** and must ship: an entry in `CHECKSUMS.txt`, sessions-first lock ordering, wide `pg_catalog` dumps in its test, and usually more than one guard.
5. **No unconditional `migrate force`.** A non-local database means stop the unit and get an owner decision; never rewrite its `schema_migrations` row.
6. **PostgreSQL owns** uniqueness, immutable evidence, fencing, exact accounting and concurrency invariants. **Go owns** workflow, provider calls, bounded orchestration, retries, terminalization. Never move a money invariant into Go to make a test pass.
7. **"Real production composition" starts at `app.New`**, or the exact envconfig → process-mode → `Init` → `Provision` → task/router sequence on a freshly migrated PostgreSQL. Mock only RPC, indexer and signer boundaries. Inserting production-owned rows or calling a worker directly proves nothing.
8. **Never case-fold a non-EVM address. Never compare a database clock decision against an application clock** — if a CHECK compares against `clock_timestamp()`, read the value back from the database.
9. **Every new guard must be shown non-vacuous** by removing or inverting it and watching a test fail. Count PASS lines, not absence of FAIL — a mutation that does not compile produces zero FAIL lines and reads exactly like a passing test.
10. **Do not satisfy a requirement by weakening an assertion, relabeling a capability, or making a required v1 feature permanently unavailable** (DoD §3 rule 14). This binds Phase 0: deletion must remove dead generations, never live requirements.
11. **A backtick inside a Go raw-string SQL literal terminates the string** — never use one in an inline SQL comment.
12. **Mainnet stays fail-closed.** Release admission needs DoD §9's eight human gates. No repo test or agent report can complete one.

### Verification gate (DoD §6) — run from `application/backend`

```sh
go build ./...
go vet -p=1 ./...
go test -count=1 -p=1 ./...
```

Plus the race matrix and the repository serialization regex in DoD §6, which must stay identical to `.github/workflows/ci.yml`.

**Practical note:** `-p=1` is the gate; `-p 4` is the fast local loop (full suite ≈ 6 min wall clock, slowest packages `repositories` 184s, `evmoutbound` 148s). Default `-p` starves this host — 14 Postgres containers — and flakes with connection resets.

---

## File Structure

### Phase 0 — deleted outright

| Path | Lines | Why |
|---|---|---|
| `internal/walletsync/` (whole tree) | 2,591 code + 2,540 test | Superseded by `internal/historybackfill/`. Its `Provider` enum only ever covered `etherscan_v2`/`tronscan`; `historybackfill` covers all five families and is what writes `history_sync_status`. |
| `internal/tasks/{bitcoin,ethereum,solana,tron}/` | 599 code | Legacy block-polling ingestion. Replaced by `internal/chainsync/*/live`. |
| `application/deploy/local/seed_demo.sql` | 1 file | Referenced only by a generated HTML doc. `TRUNCATE`s the real catalog and attaches **mainnet** USDT/USDC contracts to Nile/Sepolia rows with fake addresses. Dead *and* actively misleading. |
| `docs/codebase-discovery.md`, `docs/PRESENTATION_PROMPT.md`, `docs/fiatless-architecture-explainer.html`, `docs/discovery/` | 940 KB | Untracked generated artifacts. Zero code references. |

`internal/tasks/` itself **stays** — `factory.go`, `task.go`, `health.go` are the scheduler and heartbeat used by canonical lanes.

### Phase 0 — modified

| Path | Change |
|---|---|
| `internal/app/chains/evm.go`, `tron.go` | Drop `walletsync` imports, `initWalletSync`, the `engine`/`sources` fields and the `*_WALLET_SYNC_*` config block |
| `internal/app/chains/{bitcoin,evm,solana,tron,xrpl}.go` | Flip `*_CANONICAL_ENABLED` default to `true`; delete the legacy branch in each `Tasks()` |
| `internal/app/chains/canonical_task_coverage.go` | `requireCanonicalOnMainnet` → `requireCanonical` (no testnet exemption once legacy is gone) |
| `internal/tasks/factory.go` | Remove the four legacy chain-task constructors |
| `internal/evmsweep/*` | The five collapses (Tasks 5–9) |
| `.env.example` | Remove `*_WALLET_SYNC_*`; restate canonical defaults. `internal/config/documented_env_test.go` enforces every `env:` tag is documented — it will fail until this is done. |

### Phase 2 — created

| Path | Responsibility |
|---|---|
| `application/deploy/testnet/compose.yml` | Local compose + chain env surface (today's `local/compose.yml` sets **no** chain vars, so every chain boots disabled) |
| `application/deploy/testnet/testnet.env.reference` | Documented per-chain testnet endpoints, keys, enable flags |
| `internal/livechain/` (new package, `//go:build livechain`) | The live-chain acceptance harness: allocate → fund → confirm → sweep → withdraw, driven through the public API |
| `internal/ops/treasury_address.go` | `fiatless treasury-address <network>` — prints the derived treasury so an operator can fund it. Today the address is derived at mnemonic index 0 and never surfaced. |
| `.github/workflows/testnet-soak.yml` | `workflow_dispatch` + scheduled soak. Must be a separate workflow — the tree has **zero** build tags today, so `go test ./...` in the `backend` job would otherwise pick up network tests. |

---

# PHASE 0 — Delete the dead generation

Target: ~8,550 lines of Go removed, plus 940 KB of docs. No behavior change on the canonical path; the legacy path stops existing.

**Order matters.** Free deletions first, then the fork removal, then the money-path collapse — safest-first inside that. Commit after every task.

---

### Task 1: Delete untracked generated documentation

**Files:**
- Delete: `docs/codebase-discovery.md`, `docs/PRESENTATION_PROMPT.md`, `docs/fiatless-architecture-explainer.html`, `docs/discovery/`

**Interfaces:**
- Consumes: nothing
- Produces: nothing

- [ ] **Step 1: Prove nothing references them**

```bash
cd /home/rmalenko/devforth/fiatless
rg -l 'codebase-discovery|PRESENTATION_PROMPT|fiatless-architecture-explainer|docs/discovery' \
  --glob '!docs/codebase-discovery.md' \
  --glob '!docs/PRESENTATION_PROMPT.md' \
  --glob '!docs/fiatless-architecture-explainer.html' \
  --glob '!docs/discovery/**'
```

Expected: no output.

- [ ] **Step 2: Confirm all four are untracked**

```bash
git status --porcelain docs/
```

Expected: four `??` lines and nothing else. If any line starts with `M` or ` M`, **stop** — a tracked file changed and must be handled separately.

- [ ] **Step 3: Delete**

```bash
rm -f docs/codebase-discovery.md docs/PRESENTATION_PROMPT.md docs/fiatless-architecture-explainer.html
rm -rf docs/discovery/
```

- [ ] **Step 4: Verify the tree is clean of them**

```bash
git status --porcelain docs/
```

Expected: no output.

- [ ] **Step 5: No commit needed** — the files were untracked. Note the removal in the Phase 0 checkpoint instead.

---

### Task 2: Delete `seed_demo.sql`

**Files:**
- Delete: `application/deploy/local/seed_demo.sql`

- [ ] **Step 1: Prove it is wired to nothing**

```bash
cd /home/rmalenko/devforth/fiatless
rg -l 'seed_demo' --glob '!docs/**'
```

Expected: no output. (Before Task 1 it also matched the generated HTML; that file is now gone.)

- [ ] **Step 2: Read it once before deleting**

```bash
head -40 application/deploy/local/seed_demo.sql
```

Confirm what the audit found: it `TRUNCATE`s `sweeps, transactions, sweeping_sessions, wallets, wallet_meta, tokens, blockchains, chains, coins CASCADE` and inserts mainnet contract addresses (`TR7NHq…`, `0xdAC17…`) against Nile/Sepolia blockchain rows.

- [ ] **Step 3: Delete and confirm compose still renders**

```bash
git rm application/deploy/local/seed_demo.sql
docker compose -f application/deploy/local/compose.yml config >/dev/null && echo "compose OK"
```

Expected: `compose OK`.

- [ ] **Step 4: Commit**

```bash
git add application/deploy/local/seed_demo.sql
git commit -m "Delete unwired demo seed that truncates the real catalog

seed_demo.sql was referenced by no code path. It TRUNCATEs the live
reference catalog and attaches mainnet USDT/USDC contract addresses to
Nile and Sepolia blockchain rows with placeholder wallet addresses, so
running it against any environment would corrupt asset identity."
```

---

### Task 3: Delete the orphaned walletsync families

`internal/walletsync/{bitcoin,solana,xrpl}` have zero importers anywhere in the module — production or test. Deleting them cannot break a compile. Do this before Task 4 so Task 4's diff is only the wired code.

**Files:**
- Delete: `internal/walletsync/bitcoin/`, `internal/walletsync/solana/`, `internal/walletsync/xrpl/`

- [ ] **Step 1: Prove zero importers**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
for p in bitcoin solana xrpl; do
  echo "--- walletsync/$p ---"
  rg -l "walletsync/$p\"" --type go
done
```

Expected: three headers, no file paths under any of them.

- [ ] **Step 2: Confirm against the import graph**

```bash
go list ./... | sort > /tmp/all.txt
go list -deps ./cmd/... | grep '^fiatless/' | sort > /tmp/reachable.txt
comm -23 /tmp/all.txt /tmp/reachable.txt
```

Expected output includes exactly these three:

```
fiatless/internal/walletsync/bitcoin
fiatless/internal/walletsync/solana
fiatless/internal/walletsync/xrpl
```

(`internal/release`, `internal/schemaupgrade`, `internal/testutil` also appear. Those are **test-only by design** — `internal/release/doc.go` says so explicitly, and `internal/release/restore_contract_test.go` is the best-mutation-tested file in the repo. Do not touch them.)

- [ ] **Step 3: Delete**

```bash
git rm -r internal/walletsync/bitcoin internal/walletsync/solana internal/walletsync/xrpl
```

- [ ] **Step 4: Build and run the gate**

```bash
go build ./... && go vet -p=1 ./... && go test -count=1 -p 4 ./internal/...
```

Expected: build clean, vet clean, 68 → 65 packages `ok`, 0 `FAIL`.

- [ ] **Step 5: Commit**

```bash
git add -A internal/walletsync
git commit -m "Delete three walletsync families that were never in the binary

walletsync/{bitcoin,solana,xrpl} had zero importers in the module. The
2026-07-27 audit recorded them as outside the production dependency
closure; deadcode reports 40 unreachable functions across the three.
internal/historybackfill supersedes them and covers all five families."
```

---

### Task 4: Remove the legacy ingestion fork

This is the task that makes Phase 2 meaningful. After it, canonical is the only ingestion path and testnet runs what mainnet runs.

**Files:**
- Delete: `internal/walletsync/` (remainder: `walletsync.go`, `engine.go`, `mapping.go`, `evm/`, `tron/`, and tests)
- Delete: `internal/tasks/{bitcoin,ethereum,solana,tron}/`
- Modify: `internal/tasks/factory.go`, `internal/app/chains/evm.go`, `internal/app/chains/tron.go`, `internal/app/chains/canonical_task_coverage.go`, `.env.example`

**Interfaces:**
- Consumes: `internal/historybackfill` (already wired for all five families in `internal/app/chains/*.go`)
- Produces: `requireCanonical(chain string, enabled bool, setting string) error` — replaces `requireCanonicalOnMainnet`, same signature minus the `mode config.Mode` parameter.

- [ ] **Step 1: Write the failing test — a chain with canonical off must refuse to start**

Add to `internal/app/chains/canonical_config_test.go`:

```go
func TestEveryChainRefusesToStartWithoutCanonicalIngestion(t *testing.T) {
	// Before this change the testnet exemption let a chain boot on legacy
	// ingestion, so a testnet soak proved nothing about the mainnet path.
	// Both modes must now refuse identically.
	for _, mode := range []config.Mode{config.ModeTestnet, config.ModeMainnet} {
		for _, chain := range []string{"Bitcoin", "EVM", "Solana", "Tron", "XRPL"} {
			t.Run(string(mode)+"/"+chain, func(t *testing.T) {
				err := requireCanonical(chain, false, chain+"_CANONICAL_ENABLED")
				if err == nil {
					t.Fatalf("%s in %s mode accepted canonical=false; legacy "+
						"ingestion no longer exists, so this would schedule nothing", chain, mode)
				}
				if !strings.Contains(err.Error(), chain+"_CANONICAL_ENABLED") {
					t.Fatalf("refusal does not name the setting an operator must fix: %v", err)
				}
			})
		}
	}
}

func TestCanonicalEnabledIsAccepted(t *testing.T) {
	// Anti-vacuity: prove the refusal is conditional, not unconditional.
	if err := requireCanonical("EVM", true, "EVM_CANONICAL_ENABLED"); err != nil {
		t.Fatalf("canonical=true must be accepted: %v", err)
	}
}
```

- [ ] **Step 2: Run it and watch it fail to compile**

```bash
go test ./internal/app/chains -run TestEveryChainRefusesToStartWithoutCanonicalIngestion
```

Expected: `undefined: requireCanonical`. A compile failure here is the correct first failure — but per Global Constraint 9, remember that a non-compiling mutation later in this task would produce zero FAIL lines and look like success. Count PASS lines.

- [ ] **Step 3: Replace the mode-conditional refusal**

In `internal/app/chains/canonical_task_coverage.go`, replace `requireCanonicalOnMainnet` with:

```go
// requireCanonical refuses a chain that is not running canonical ingestion.
//
// There is no longer a second ingestion path to fall back to. Before the
// legacy generation was deleted this check exempted testnet, which meant a
// testnet deployment exercised code mainnet never runs — the exact reason a
// soak on it could not certify anything. Now both modes refuse identically:
// with canonical off a chain schedules no ingestion at all, and a silently
// idle chain looks exactly like a healthy one.
func requireCanonical(chain string, enabled bool, setting string) error {
	if enabled {
		return nil
	}
	return fmt.Errorf(
		"%s requires %s=true: canonical ingestion is the only ingestion path, "+
			"so without it this chain records nothing while appearing healthy",
		chain, setting)
}
```

Update the five call sites (`bitcoin.go:349`, `evm.go`, `solana.go:157`, `tron.go:179`, `xrpl.go:133`) to drop the `c.cfg.Mode` argument.

- [ ] **Step 4: Run the test to verify it passes**

```bash
go test ./internal/app/chains -run 'TestEveryChainRefusesToStartWithoutCanonicalIngestion|TestCanonicalEnabledIsAccepted' -v
```

Expected: 11 PASS lines (10 subtests + the positive case), 0 FAIL.

- [ ] **Step 5: Flip the five canonical defaults to true**

`internal/app/chains/evm.go:91`:

```go
	CanonicalEnabled          bool   `env:"EVM_CANONICAL_ENABLED, default=true"`
```

And the equivalent field in each of `internal/chainsync/{bitcoin,tron,solana,xrpl}/runtime/runtime.go` (`runtime.go:77`, `:65`, `:74`, `:104`).

- [ ] **Step 6: Delete the legacy packages and their wiring**

```bash
git rm -r internal/walletsync internal/tasks/bitcoin internal/tasks/ethereum \
          internal/tasks/solana internal/tasks/tron
```

Then remove from `internal/tasks/factory.go` the four imports (`bitcoinTasks`, `ethereumTasks`, `solanaTasks`, `tronTasks`) and every constructor that uses them. Remove from `internal/app/chains/evm.go`: the `walletsync`/`evm_sync` imports, the `engine *walletsync.Engine` and `sources map[int64]walletsync.Source` fields, `initWalletSync`, and the `WalletSyncEnabled`/`Etherscan*`/`WalletSyncConfirmations` config fields. Do the same for `tron.go`.

Keep `pkg/services/etherscan` and `pkg/services/tronscan` — `internal/historybackfill/{evm,tron}` still use them as *discovery* sources, which DoD §2 permits (*"An indexer may enumerate candidate transaction identities… It never supplies final money"*).

- [ ] **Step 7: Update `.env.example` and run the documentation test**

Remove every `*_WALLET_SYNC_*` entry; update the five `*_CANONICAL_ENABLED` lines to `default=true`.

```bash
go test ./internal/config -run TestEveryEnvironmentVariableIsDocumented -v
```

Expected: PASS. This test enforces that every `env:` struct tag in the codebase is documented in `.env.example`, so it fails loudly if a removed field was missed. Use the full name — `-run TestDocumentedEnv` matches nothing and would print `ok` having run zero tests.

- [ ] **Step 8: Confirm nothing legacy survives in the binary**

```bash
go list -deps ./cmd/... | grep -E 'walletsync|tasks/(bitcoin|ethereum|solana|tron)'
```

Expected: no output.

- [ ] **Step 9: Run the full gate**

```bash
go build ./... && go vet -p=1 ./... && go test -count=1 -p 4 ./internal/...
```

Expected: 0 `FAIL`. Some `internal/app/chains` tests asserting legacy task registration will fail first — those tests are asserting the deleted behavior and should be deleted with it, **not** weakened (Global Constraint 10). Delete only tests whose subject is the legacy path; if a test covers both paths, keep the canonical half.

- [ ] **Step 10: Commit**

```bash
git add -A internal/walletsync internal/tasks internal/app/chains .env.example \
        internal/chainsync/bitcoin/runtime internal/chainsync/tron/runtime \
        internal/chainsync/solana/runtime internal/chainsync/xrpl/runtime
git commit -m "Delete the legacy ingestion generation; canonical is the only path

internal/app/chains/evm.go documented that canonical mode 'replaces
(never runs alongside) the legacy EVMBlocks + WalletSync tasks', but
every *_CANONICAL_ENABLED defaulted false, so a testnet deployment ran
the legacy path — different accounting, no spend gates, no reorg
reversal — while mainnet refused to start on it. Bitcoin and XRPL
scheduled nothing at all in that configuration.

Deletes internal/walletsync (superseded by internal/historybackfill,
which covers all five families) and the four legacy block-polling task
packages. Flips the five canonical defaults to true and drops the
testnet exemption in the startup refusal."
```

---

### Task 5: Collapse the sweep task builders

First of five collapses, ordered safest-first. `{tron,solana,xrpl}_tasks.go` are three copies of a six-element `[]tasks.Task` literal differing only in the `canonical-<chain>-sweep-*` name string.

**Files:**
- Modify: `internal/evmsweep/tasks.go`, `tron_tasks.go`, `solana_tasks.go`, `xrpl_tasks.go`

**Interfaces:**
- Consumes: `ProtocolProfile` (`internal/evmsweep/protocol.go:33`) and its instances `TronProfile:174`, `SolanaProfile:206`, `XRPLProfile:294`; the existing `WorkerConfig`
- Produces: `sweepTasks(chain string, w laneWorker, cfg WorkerConfig) []tasks.Task`
- Produces: **new interface** `laneWorker` — the six method handles the builder needs, satisfied today by `*TronSweepWorker`, `*SolanaSweepWorker` and `*XRPLSweepWorker` without changing any of them:

```go
type laneWorker interface {
	QueueSessions(context.Context) error
	ReserveNext(context.Context) error
	PlanNext(context.Context) error
	ProcessNext(context.Context) error
	SettleNext(context.Context) error
	RecoverExpired(context.Context) error
}
```

Task 8's `chainSweepWorker` implements this same interface — the two tasks share it rather than declaring a second one.

- [ ] **Step 1: Write the failing test — task names must not change**

Add `internal/evmsweep/tasks_collapse_test.go`:

```go
func TestCollapsedSweepTasksKeepEveryRegisteredName(t *testing.T) {
	// Task names are the scheduler's identity and appear in task_health rows
	// and readiness. Renaming one silently retires a lane, so the collapse
	// must be name-for-name identical to what the three builders produced.
	want := map[string][]string{
		"tron": {
			"canonical-tron-sweep-session", "canonical-tron-sweep-reserve",
			"canonical-tron-sweep-planning", "canonical-tron-sweep-broadcast",
			"canonical-tron-sweep-settlement", "canonical-tron-sweep-recovery",
		},
		"solana": {
			"canonical-solana-sweep-session", "canonical-solana-sweep-reserve",
			"canonical-solana-sweep-planning", "canonical-solana-sweep-broadcast",
			"canonical-solana-sweep-settlement", "canonical-solana-sweep-recovery",
		},
		"xrpl": {
			"canonical-xrpl-sweep-session", "canonical-xrpl-sweep-reserve",
			"canonical-xrpl-sweep-planning", "canonical-xrpl-sweep-broadcast",
			"canonical-xrpl-sweep-settlement", "canonical-xrpl-sweep-recovery",
		},
	}
	for chain, names := range want {
		t.Run(chain, func(t *testing.T) {
			got := sweepTasks(chain, stubLaneWorker{}, WorkerConfig{})
			if len(got) != len(names) {
						t.Fatalf("task count = %d, want %d", len(got), len(names))
			}
			seen := make(map[string]bool, len(got))
			for _, task := range got {
				seen[task.Name] = true
			}
			for _, name := range names {
				if !seen[name] {
					t.Errorf("missing task %q — this lane would never be scheduled", name)
				}
			}
		})
	}
}
```

Note Tron additionally registers `canonical-tron-sweep-expiry`; it is genuinely Tron-only (the trigger-backed no-send proof reads `tron_sweep_transaction_intents` by name) and must stay outside the shared builder. Append it at the Tron call site.

- [ ] **Step 2: Run it and watch it fail**

```bash
go test ./internal/evmsweep -run TestCollapsedSweepTasksKeepEveryRegisteredName
```

Expected: `undefined: sweepTasks`.

- [ ] **Step 3: Add the shared builder to `tasks.go`**

```go
// sweepTasks builds the six lane loops every account-model sweep registers.
// The three per-chain builders it replaces differed only in the chain segment
// of each name; Tron's expiry loop is appended by its caller because only Tron
// has a trigger-backed proof that no send occurred.
func sweepTasks(chain string, w laneWorker, cfg WorkerConfig) []tasks.Task {
	prefix := "canonical-" + chain + "-sweep-"
	return []tasks.Task{
		{Name: prefix + "session", Interval: cfg.SessionInterval, Do: w.QueueSessions},
		{Name: prefix + "reserve", Interval: cfg.ReserveInterval, Do: w.ReserveNext},
		{Name: prefix + "planning", Interval: cfg.PlanInterval, Do: w.PlanNext},
		{Name: prefix + "broadcast", Interval: cfg.BroadcastInterval, Do: w.ProcessNext},
		{Name: prefix + "settlement", Interval: cfg.SettleInterval, Do: w.SettleNext},
		{Name: prefix + "recovery", Interval: cfg.RecoveryInterval, Do: w.RecoverExpired},
	}
}
```

Replace the bodies of the three per-chain builders with a call to it.

- [ ] **Step 4: Run to verify it passes, then run the whole package**

```bash
go test ./internal/evmsweep -run TestCollapsedSweepTasksKeepEveryRegisteredName -v
go test -count=1 ./internal/evmsweep ./internal/app/chains
```

Expected: 3 subtests PASS; both packages `ok`.

- [ ] **Step 5: Prove the guard is non-vacuous**

Temporarily change `prefix + "session"` to `prefix + "sessions"`, rerun the test, confirm it FAILS naming the missing task, then revert **by editing the file back** — not with `git checkout` (Global Constraint 2).

- [ ] **Step 6: Commit**

```bash
git add internal/evmsweep
git commit -m "Collapse three identical sweep task builders onto one

tron_tasks.go, solana_tasks.go and xrpl_tasks.go were three copies of a
six-element task literal differing only in the chain segment of each
name. Tron's expiry loop stays at its call site: only Tron has the
trigger-backed proof that no send occurred."
```

---

### Task 6: Collapse the native-plan reservation entrypoints

`ReserveLatestTronNativePlan` (`tron_reservation.go:34`), `…Solana…` (`solana_reservation.go:38`) and `…XRPL…` (`xrpl_reservation.go:41`) are 146-line functions whose entire genuine delta is three call sites. Everything else — `normalizeReservePlanRequest`, `findNativeReservation`, `nativePlanQuoteFreshness`, `lockAndRequireFreeEVMLanes`, `lockNativeReservationAccount`, `markSweepItemReserved`, `insertNativeFeeReservation`, `normalizeReservationError` — is already shared in `reservation.go`.

**Files:**
- Modify: `internal/evmsweep/reservation.go`, `tron_reservation.go`, `solana_reservation.go`, `xrpl_reservation.go`

**Interfaces:**
- Consumes: `ProtocolProfile`; the existing shared helpers in `reservation.go`; the existing sentinels `ErrReservationConflict` and `ErrReservationStale`. The three entrypoints today are `(s *Store) ReserveLatest{Tron,Solana,XRPL}NativePlan(ctx context.Context, request ReservePlanRequest, network <Chain>PlanningNetwork) (EVMSweepFeeReservation, bool, error)` — note the receiver is `*Store`, the result is a `(value, found, error)` triple, and the plan type is `models.EVMSweepNativePlan`.
- Produces: `reserveLatestNativePlan[N any](s *Store, ctx context.Context, request ReservePlanRequest, network N, profile ProtocolProfile, plan nativePlanner[N], validate nativePlanValidator) (EVMSweepFeeReservation, bool, error)`, with `type nativePlanner[N any] func(context.Context, uuid.UUID, uuid.UUID, N) (models.EVMSweepNativePlan, bool, error)` and `type nativePlanValidator func(models.EVMSweepNativePlan, ReservePlanRequest) bool`. Generic over the network type because Task 7 has not yet collapsed `TronPlanningNetwork`/`SolanaPlanningNetwork`/`XRPLPlanningNetwork` into one.
- Produces: **new sentinel** `ErrInvalidReservationNetwork` in `reservation.go`. It does not exist today — each per-chain entrypoint refused a foreign network inline with an unexported `valid<Chain>ReservationNetwork` check and returned `(zero, false, nil)`, which is indistinguishable from "no work". Declare it alongside `ErrReservationConflict` so the refusal has one identity a caller can match on.

- [ ] **Step 1: Write the failing test — each chain must reject another chain's network**

Add to `internal/evmsweep/reservation_test.go`:

```go
func TestGenericReservationRefusesAForeignNamespace(t *testing.T) {
	// The three collapsed entrypoints each validated their own namespace
	// inline. Routing them through one function must not let a Solana
	// network reserve against the Tron planner: sweepReservationToken is
	// salted per chain, so a crossed profile would mint a valid-looking
	// token for the wrong lane.
	db := testutil.NewPostgresDB(t)
	store := &Store{db: db}

	for _, tc := range []struct {
		name      string
		profile   ProtocolProfile
		reference string
	}{
		{"tron profile rejects an eip155 reference", TronProfile, "1"},
		{"solana profile rejects a tron reference", SolanaProfile, "0x2b6653dc"},
		{"xrpl profile rejects a solana reference", XRPLProfile, "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, found, err := reserveLatestNativePlan(
				store, t.Context(),
				ReservePlanRequest{NetworkReference: tc.reference},
				TronPlanningNetwork{}, // any network value; the profile is what decides
				tc.profile,
				func(context.Context, uuid.UUID, uuid.UUID, TronPlanningNetwork) (models.EVMSweepNativePlan, bool, error) {
					t.Fatal("planner ran for a network the profile should have refused")
					return models.EVMSweepNativePlan{}, false, nil
				},
				func(models.EVMSweepNativePlan, ReservePlanRequest) bool { return true },
			)
			if found {
				t.Fatal("a foreign network reference produced a reservation")
			}
			if !errors.Is(err, ErrInvalidReservationNetwork) {
				t.Fatalf("got %v, want ErrInvalidReservationNetwork — a nil error "+
					"here is the old behaviour, where a refused network was "+
					"indistinguishable from a lane with no work", err)
			}
		})
	}
}
```

The `errors.Is` check matters: per session history, "the INSERT was refused" passes on a misspelled column. Assert *which* error.

- [ ] **Step 2: Run and watch it fail**

```bash
go test ./internal/evmsweep -run TestGenericReservationRefusesAForeignNamespace
```

Expected: `undefined: (*ExecutionStore).reserveLatestNativePlan`.

- [ ] **Step 3: Add the generic entrypoint to `reservation.go`**

Move the shared 143 lines out of `tron_reservation.go` into a `reserveLatestNativePlan` that takes `profile ProtocolProfile` and the two closures. Replace `validTronReservationNetwork(network)` with `matchesPOSIX(profile.ReferencePattern, req.NetworkReference)`, and `tronSweepReservationToken(id)` with the already-generic `sweepReservationToken(id, profile.Namespace)` (`lane.go:322`).

- [ ] **Step 4: Rewrite the three entrypoints as thin wrappers**

```go
func (s *ExecutionStore) ReserveLatestTronNativePlan(
	ctx context.Context, req ReservePlanRequest,
) (*NativeReservation, error) {
	return s.reserveLatestNativePlan(ctx, req, TronProfile,
		func(c context.Context, r ReservePlanRequest) (*NativePlan, bool, error) {
			return s.PlanTronNativeLeg(c, r)
		},
		func(p NativePlan, r ReservePlanRequest) bool {
			return validTronNativePlan(p, r)
		})
}
```

Repeat for Solana and XRPL with their own profile, planner and validator.

- [ ] **Step 5: Run the package and the race matrix for it**

```bash
go test -count=1 ./internal/evmsweep
go test -race -count=1 -run 'TestEVMSweepReservationAndCancellationRacesRemainSingleOwner|TestEVMSweepMixedWithdrawalAndSweepReservationsSerializeSameAccount' ./internal/repositories
```

Expected: both `ok`. These two are named in the DoD §6 authoritative serialization regex — a reservation change must clear them.

- [ ] **Step 6: Prove non-vacuity**

Change `matchesPOSIX(profile.ReferencePattern, …)` to `true`, rerun Step 1's test, confirm all three subtests FAIL, then edit back.

- [ ] **Step 7: Commit**

```bash
git add internal/evmsweep
git commit -m "Collapse three native-plan reservation entrypoints onto ProtocolProfile

The Tron, Solana and XRPL entrypoints were 146-line functions whose only
genuine delta was three call sites; every helper they called already
lived in reservation.go. ProtocolProfile (protocol.go:33) already
carried the namespace, reference pattern and address rules each one
re-checked inline, and sweepReservationToken/nextReservableSweepItem
were already namespace-parameterised."
```

---

### Task 7: Collapse the observation entrypoints and network types

Three byte-identical copies of one function, five structurally identical network types, four more planning types.

**Files:**
- Modify: `internal/evmsweep/native_balance_observation.go`, `erc20_balance_observation.go`, `tron_native_observation.go`, `solana_observation.go`, `solana_node.go`, `xrpl_observation.go`, `network_identity.go`

**Interfaces:**
- Consumes: `ProtocolProfile`, `NetworkIdentity.resolveProfile()` (`network_identity.go:66`)
- Produces: `headBalanceIsConsistent(head, confirmed *big.Int) bool`; `sweepNetwork[N any]{blockchainID uuid.UUID, reference string, provider string, node N, policyDigest string}`

- [ ] **Step 1: Write the failing test for the shared balance predicate**

Add to `internal/evmsweep/observation_test.go`:

```go
func TestHeadBalanceIsConsistent(t *testing.T) {
	// Replaces three byte-identical per-chain copies. A wrong ZERO here
	// silently skips a funded wallet, so each boundary is asserted rather
	// than sampled.
	n := func(i int64) *big.Int { return big.NewInt(i) }
	for _, tc := range []struct {
		name             string
		head, confirmed  *big.Int
		want             bool
	}{
		{"head above confirmed is a later deposit", n(500), n(100), true},
		{"head equal to confirmed", n(100), n(100), true},
		{"head below confirmed cannot happen under the address lane mutex", n(99), n(100), false},
		{"negative head", n(-1), n(0), false},
		{"negative confirmed", n(0), n(-1), false},
		{"nil head", nil, n(0), false},
		{"nil confirmed", n(0), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := headBalanceIsConsistent(tc.head, tc.confirmed); got != tc.want {
				t.Fatalf("headBalanceIsConsistent(%v, %v) = %v, want %v",
					tc.head, tc.confirmed, got, tc.want)
			}
		})
	}
}
```

The 500/100 case matters: session history records that fixtures whose right and wrong answers coincide have twice hidden real bugs. `head == confirmed` alone would pass a `>` implementation.

- [ ] **Step 2: Run and watch it fail**

```bash
go test ./internal/evmsweep -run TestHeadBalanceIsConsistent
```

Expected: `undefined: headBalanceIsConsistent`.

- [ ] **Step 3: Add the shared predicate; delete the three copies**

Add to `native_balance_observation.go`:

```go
// headBalanceIsConsistent reports whether a head-of-chain balance can coexist
// with the confirmed one. Head may exceed confirmed -- later deposits -- but
// never fall short of it, because the address lane mutex means nothing else
// spends from this address.
func headBalanceIsConsistent(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	return head.Cmp(confirmed) >= 0
}
```

Delete `tronHeadBalanceIsConsistent` (`tron_native_observation.go:198`), `xrplHeadBalanceIsConsistent` (`xrpl_observation.go:341`) and `solanaHeadBalanceIsConsistent` (`solana_node.go:306`); repoint their callers.

- [ ] **Step 4: Collapse the network types**

Replace `NativeObservationNetwork`, `ERC20ObservationNetwork`, `TronObservationNetwork`, `SolanaObservationNetwork` and `XRPLObservationNetwork` with one generic `sweepNetwork[N any]`, and the four `*PlanningNetwork` types likewise. Each constructor keeps `nilInterface(node)`, `validObservationProvider` and `matchesPOSIX(profile.ReferencePattern, reference)` — now reading the pattern from the passed profile.

- [ ] **Step 5: Run the package**

```bash
go test -count=1 ./internal/evmsweep ./internal/app/chains
```

Expected: both `ok`.

- [ ] **Step 6: Prove non-vacuity**

Change `head.Cmp(confirmed) >= 0` to `> 0`; confirm the "head equal to confirmed" subtest FAILS; edit back.

- [ ] **Step 7: Commit**

```bash
git add internal/evmsweep
git commit -m "Collapse three identical balance predicates and nine network types

tronHeadBalanceIsConsistent, xrplHeadBalanceIsConsistent and
solanaHeadBalanceIsConsistent were byte-identical apart from two comment
lines. The five *ObservationNetwork and four *PlanningNetwork types were
the same {blockchainID, reference, provider, node} shape with the same
three-check constructor."
```

---

### Task 8: Collapse the sweep worker lifecycle

`PlanNext`, `SettleNext`, `RecoverExpired`, `QueueSessions`, `String`, `GoString` are line-identical across `tron_worker.go`, `solana_worker.go` and `xrpl_worker.go`. `ProcessNext` differs in four lines.

**Files:**
- Modify: `internal/evmsweep/worker.go`, `tron_worker.go`, `solana_worker.go`, `xrpl_worker.go`

**Interfaces:**
- Consumes: `ProtocolProfile`, `headBalanceIsConsistent` (Task 7), `sweepTasks` and `laneWorker` (Task 5), the existing `ErrInvalidSweepWorker` (`lane.go`)
- Produces: `chainSweepWorker` struct — implements `laneWorker` from Task 5, so `sweepTasks` builds its schedule unchanged
- Produces: `chainLane` interface, the three genuinely per-chain operations: `observe(ctx context.Context, candidate SweepCandidate) (uuid.UUID, error)`, `reserve(ctx context.Context, candidate SweepCandidate) error`, `broadcast(ctx context.Context, wire []byte, expectedHash string) (string, error)`
- Produces: `newChainSweepWorker(profile ProtocolProfile, lane chainLane, cfg WorkerConfig) (*chainSweepWorker, error)` — returns `ErrInvalidSweepWorker` when the lane's namespace disagrees with the profile, replacing the three per-chain `ErrInvalid{Tron,Solana,XRPL}SweepWorker` sentinels

**`worker.go` (EVM) keeps its own type.** It carries reconciliation the other three lack — `canonical-evm-sweep-reconciliation`, `-reorg-escalation` and `-unpreparable` have no counterpart elsewhere.

- [ ] **Step 1: Write the failing test — a worker must refuse a lane from another chain**

```go
func TestChainSweepWorkerRefusesAMismatchedLane(t *testing.T) {
	// Each per-chain constructor validated its own namespace in a 48-line
	// block. One generic constructor must keep that refusal, or a Solana
	// worker could drive the XRPL lane and sign against the wrong reserve.
	_, err := newChainSweepWorker(TronProfile, stubLane{namespace: XRPLProfile.Namespace}, WorkerConfig{})
	if err == nil {
		t.Fatal("a worker accepted a lane from a different chain")
	}
	if !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("got %v, want ErrInvalidSweepWorker", err)
	}
}

func TestChainSweepWorkerAcceptsItsOwnLane(t *testing.T) {
	if _, err := newChainSweepWorker(TronProfile, stubLane{namespace: TronProfile.Namespace}, WorkerConfig{}); err != nil {
		t.Fatalf("matching lane must be accepted: %v", err)
	}
}
```

- [ ] **Step 2: Run and watch it fail**

```bash
go test ./internal/evmsweep -run TestChainSweepWorkerRefusesAMismatchedLane
```

Expected: `undefined: newChainSweepWorker`.

- [ ] **Step 3: Introduce `chainSweepWorker` and `chainLane`; rewrite the three workers as lane implementations**

Keep per-chain: `broadcast*Sweep`, `observeForStandard` (XRPL's inlines its reserve read — see the do-not-collapse list), and Tron's `TerminaliseExpired`.

- [ ] **Step 4: Collapse the three `*SweepBroadcaster` interfaces into one `rawBroadcaster`**

Each has exactly one implementation, constructed at exactly one site (`internal/app/chains/tron.go:329`, `solana.go:318`, `xrpl.go:558`). The capability-split argument in their doc comments is sound — keep it, stated once.

- [ ] **Step 5: Run the package plus the non-EVM race matrix**

```bash
go test -count=1 ./internal/evmsweep ./internal/app/chains
go test -race -count=1 -p=1 ./internal/tronoutbound ./internal/solanaoutbound ./internal/xrploutbound
```

Expected: all `ok`.

- [ ] **Step 6: Prove non-vacuity** — pass `XRPLProfile` where `TronProfile` is expected in the positive test and confirm it FAILS; edit back.

- [ ] **Step 7: Commit**

```bash
git add internal/evmsweep
git commit -m "Collapse three sweep worker lifecycles onto one chainSweepWorker

PlanNext, SettleNext, RecoverExpired, QueueSessions, String and GoString
were line-identical across the Tron, Solana and XRPL workers; ProcessNext
differed in four. EVM keeps its own type -- it carries reconciliation,
reorg escalation and unpreparable terminalisation the others lack."
```

---

### Task 9: Collapse the prepare/signing envelope

**This is the money path.** Largest win (~880 lines) and the one to take most carefully. Four copies of the lock → preflight → sign → persist envelope, and four copies of the replay loader (`loadPersistedSweepAttempt` at `execution_prepare.go:1325` plus three near-clones).

**Files:**
- Modify: `internal/evmsweep/execution_prepare.go`, `signing_boundary.go`, `tron_prepare.go`, `solana_prepare.go`, `xrpl_prepare.go`, `{tron,solana,xrpl}_signing.go`

**Interfaces:**
- Consumes: `ProtocolProfile`, `chainSweepWorker` (Task 8), the existing `PreparationLease`, `deterministicExecutionIDs` and `PreparedSweepAttempt` types
- Produces: `sidecarSpec{table string, extraColumns []string, serializer string, protocol ProtocolProfile}`; `prepareSignedAttempt(ctx context.Context, spec sidecarSpec, sign signPlanFunc) (*SignedAttempt, error)`; `loadPersistedAttempt(tx *gorm.DB, lease PreparationLease, ids deterministicExecutionIDs, spec sidecarSpec) (PreparedSweepAttempt, bool, error)` — note it keeps the existing `(value, found, err)` shape of `loadPersistedSweepAttempt` (`execution_prepare.go:1325`) rather than introducing a not-found sentinel; a missing row is `found == false` with a nil error, and only a real failure populates `err`

**Do not collapse** — verified chain-specific, each with a stated reason:

| Keep separate | Reason |
|---|---|
| `insert{Tron,Solana,XRPL}SweepIntentSidecar`, `marshal{…}ProtocolIdentity` | Genuinely different columns: `ref_block_number`/`expiration` vs `account_sequence`/`last_ledger_sequence` vs Solana's blockhash horizon |
| `tron_fee_model.go`, `quoteTronNativeFee`, `tronNativeFeeEvidence` | Bandwidth/energy × governance price with free-resource offsets and an account-activation surcharge. No gas dimension to map onto; a shared struct would leave every EVM field zero and invite a reader to treat the zeros as data |
| `tron_trc20_planning.go`, `tron_expired_unsent.go` | Single aggregate fee hold spanning both legs — a different economic act. Only Tron has the trigger-backed no-send proof (`protect_evm_sweep_leg_execution` reads `tron_sweep_transaction_intents` by name) |
| XRPL reserve: `persistXRPLObservedReserve`, `ErrXRPLReserveGrew`, `xrplPlanNeedsFee` | A balance floor no other family has, re-checked between observation and signing |
| Solana `FeePayerIsSeparate`, rent/blockhash window, SPL source inspection | Already correctly modelled as profile data — do not turn it back into a per-chain branch |
| Address band literals in the profiles | Solana `{35,44}` starts at 35 to avoid Tron's exactly-34; XRPL `{24,34}` deliberately overlaps Solana. Guarded by `TestTheThreeAddressBandsDoNotOverlap` and mirrored in the migrations. Data, not code |

- [ ] **Step 1: Write the failing test — the replay loader must refuse a foreign sidecar**

```go
func TestGenericReplayLoaderRefusesAForeignSidecar(t *testing.T) {
	// Four copies of this loader each hardcoded their sidecar table. One
	// generic loader reading the table from sidecarSpec must still not find a
	// Tron row through the XRPL spec -- adopting another chain's signed bytes
	// would broadcast a transaction nothing reserved.
	db := testutil.NewPostgresDB(t)
	lease, ids := seedTronSweepAttemptFixture(t, db)

	// Positive first: the matching spec must FIND it. Without this half, a
	// loader that returns found=false for everything would pass the negative.
	_, found, err := loadPersistedAttempt(db, lease, ids, sidecarSpec{
		table:      "tron_sweep_transaction_intents",
		serializer: "tron_v1",
		protocol:   TronProfile,
	})
	if err != nil {
		t.Fatalf("matching spec errored: %v", err)
	}
	if !found {
		t.Fatal("matching spec did not find the seeded Tron attempt")
	}

	_, found, err = loadPersistedAttempt(db, lease, ids, sidecarSpec{
		table:      "xrpl_sweep_transaction_intents",
		serializer: "xrpl_v1",
		protocol:   XRPLProfile,
	})
	if err != nil {
		t.Fatalf("foreign spec must miss cleanly, not error: %v", err)
	}
	if found {
		t.Fatal("a Tron attempt was loaded through the XRPL sidecar spec")
	}
}
```

The positive half is not optional. Per session history, a lane that claims no work looks exactly like a lane with no work — a loader returning `found=false` unconditionally would satisfy the negative assertion alone.

- [ ] **Step 2: Run and watch it fail**

```bash
go test ./internal/evmsweep -run TestGenericReplayLoaderRefusesAForeignSidecar
```

Expected: `undefined: sidecarSpec`.

- [ ] **Step 3: Introduce `sidecarSpec` and the generic loader; repoint all four call sites**

- [ ] **Step 4: Introduce `prepareSignedAttempt` taking a `signPlan` closure; repoint all four**

- [ ] **Step 5: Unexport `signing_boundary.go`'s public surface**

It has **zero** exported symbols used outside the package (`SignPersistedTransfer`, `PersistedNativeTransfer`, `PersistedERC20Transfer`, `PersistedTransferInput`, `SignedPersistedTransfer`, `SweepExecutionAuthority` and the three callback types all measure 0 external references). Unexporting stops a later pass from "preserving the public API". **Keep `SignedPersistedTransfer.String`/`GoString`/`MarshalJSON`** (`signing_redaction.go:15-23`) even though `deadcode` flags them — they are invoked reflectively and return `{redacted}`.

- [ ] **Step 6: Run the full gate plus the complete race matrix**

```bash
go build ./... && go vet -p=1 ./...
go test -count=1 -p=1 ./...
go test -race -count=1 -p=1 ./internal/evmsweep ./internal/evmoutbound \
  ./internal/tronoutbound ./internal/solanaoutbound ./internal/xrploutbound \
  ./internal/bitcoinoutbound ./internal/bitcoinutxo ./internal/confirmationworker
```

Expected: 0 `FAIL` throughout. This is the gate run — use `-p=1` here, not `-p 4`.

- [ ] **Step 7: Prove non-vacuity on the money path**

Mutate `sidecarSpec.serializer` to a wrong constant at one call site; confirm a signing test FAILS; edit back. Prefer a value mutation over deleting a field — a mutation that does not compile produces zero FAIL lines and reads exactly like a passing test.

- [ ] **Step 8: Commit**

```bash
git add internal/evmsweep
git commit -m "Collapse four prepare/signing envelopes and four replay loaders

The lock-preflight-sign-persist envelope and the persisted-attempt replay
loader each existed in four near-identical copies; the real deltas were
the sidecar table, its column list and the serializer constant, now
carried by sidecarSpec. Per-chain sidecar inserts, protocol identity
marshalling, the Tron fee model and two-leg hold, the XRPL reserve and
Solana's rent/blockhash handling are untouched -- each is a genuine
protocol difference. signing_boundary.go's exported surface is
unexported; the redaction methods stay."
```

---

### Task 10: Retire dead code that is genuinely dead

`deadcode ./...` reports 120 unreachable functions. After Tasks 3–9 remove ~40 of them, triage the rest.

**Files:**
- Modify: `internal/models/*.go`, `internal/chainsync/evm/history_decoder.go`, `internal/historybackfill/types.go`, `internal/chainsync/provisioning/adopt.go`

- [ ] **Step 1: Re-run deadcode after the deletions**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
~/go/bin/deadcode ./... > /tmp/deadcode-after.txt
grep -c 'unreachable func' /tmp/deadcode-after.txt
```

- [ ] **Step 2: Classify — do NOT delete these three categories**

| Category | Examples | Why it is reachable |
|---|---|---|
| gorm `TableName()` | `WithdrawalReservation.TableName`, `EVMAccountNonceState.TableName`, 6 more in `outbound_safety.go` | Called by gorm via reflection. Deleting silently repoints a model at gorm's pluralised default table name |
| Redaction methods | `internal/evmoutbound/redaction.go` (all 6), `internal/evmsweep/signing_redaction.go` (3) | Invoked by `fmt`/`encoding/json` via reflection. They return `{redacted}` for signed transaction bytes. Deleting starts logging signing material |
| Enum `Valid()`/`Terminal()` | `OutboundProtocol.Valid`, `EVMNonceAllocationStatus.Terminal`, etc. | Check each with `rg -w` before touching. Several are called from `_test.go` only, which `deadcode` does not traverse without `-test` |

- [ ] **Step 3: Verify each remaining candidate with a text search**

For every function still listed:

```bash
rg -w '<FuncName>' --type go | grep -v '<file it is defined in>'
```

Zero hits *and* not in the three categories above → delete. Any hit → keep.

- [ ] **Step 4: Delete the confirmed-dead set; run the gate**

```bash
go build ./... && go vet -p=1 ./... && go test -count=1 -p 4 ./internal/...
```

- [ ] **Step 5: Add a regression guard**

Add `internal/repositories/gorm_tablename_test.go` asserting every model with a `TableName()` maps to a table that exists in `information_schema.tables`. This makes the "do not delete `TableName`" rule enforced rather than remembered.

- [ ] **Step 6: Commit**

```bash
git add -A
git commit -m "Delete confirmed-dead functions; guard the reflective ones

deadcode reports gorm TableName methods and the signed-transaction
redaction methods as unreachable because both are invoked reflectively.
Deleting the first repoints models at gorm's pluralised default; deleting
the second starts logging signing material. Adds a test asserting every
TableName resolves to a real table."
```

---

### Task 11: Tighten vacuous negative assertions

Not deletion — the higher-value work the test audit identified. ~60 lines of diff for a real increase in what the suite can catch.

**Files:**
- Modify: 15 identity-free assertions and 45 SQLSTATE-class-only assertions in `internal/repositories/*_test.go`

- [ ] **Step 1: Fix the 15 tests that assert an error without asserting which**

Worst first: `evm_sweep_fee_fan_out_test.go:93` and `:129`, `evm_sweep_canonical_reorg_migration_test.go:92`, `evm_sweep_erc20_balance_observation_test.go:368` and `:389`, `webhook_delivery_test.go:311`, `chain_event_foundation_test.go:283`, `bitcoin_utxo_reservation_test.go:233`, `xrpl_transaction_intent_test.go:302`, `evm_sweep_canonical_settlement_migration_test.go:88`, `withdrawal_lifecycle_events_test.go:196`.

`evm_sweep_canonical_reorg_migration_test.go:92` inserts nine `uuid.New()` FK values — it is almost certainly failing on a foreign key, never reaching the double-settlement rule it claims to test. Replace each with a real seeded FK and assert the intended constraint:

```go
	if !strings.Contains(err.Error(), "ck_evm_sweep_no_settled_leg") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
```

- [ ] **Step 2: Tighten the 45 SQLSTATE-class-only assertions**

With 739 CHECK constraints in the schema, `"23514"` does not identify which one fired. The helper already exists at `evm_sweep_native_plan_migration_test.go:304` — use `postgresConstraint(err)` and assert the name.

- [ ] **Step 3: Prove each tightened assertion is non-vacuous**

For a sample of five, invert the constraint's condition in a scratch copy of the migration, confirm the test FAILS naming that constraint, then restore by editing back.

- [ ] **Step 4: Add tests for `internal/apperr`**

154 lines, zero test references anywhere. `Kind.Status()` maps five kinds to HTTP codes with a `default: 500`, and `HandleHTTPInError` decides what reaches the client. The design is sound — `Public` is client-facing, `err` is internal, and the responder uses `public` — but nothing enforces that. Assert each `Kind` maps to its intended status, and that a response body never contains the wrapped internal cause.

- [ ] **Step 5: Run the gate and commit**

```bash
go test -count=1 -p 4 ./internal/repositories ./internal/apperr
```

```bash
git add internal/repositories internal/apperr
git commit -m "Assert which constraint refused, not merely that one did

15 negative tests asserted an error without identifying it -- several
were inserting unlinked uuid.New() foreign keys and failing on an FK
rather than the rule under test. 45 more asserted SQLSTATE 23514 against
a schema with 739 CHECK constraints. Adds the first tests for
internal/apperr, which decides what reaches an API client."
```

---

### Task 12: Phase 0 acceptance

- [ ] **Step 1: Run the complete DoD §6 gate at `-p=1`**

```bash
cd /home/rmalenko/devforth/fiatless/application/backend
go build ./... && go vet -p=1 ./... && go test -count=1 -p=1 ./...
```

Plus both race commands from DoD §6 verbatim.

- [ ] **Step 2: Run the release contract**

```bash
cd /home/rmalenko/devforth/fiatless
./scripts/release/verify-production-contract.sh
./scripts/release/verify-production-contract.sh --self-test
```

- [ ] **Step 3: Confirm scope with GitNexus**

```bash
npx gitnexus analyze   # the index is 14 days stale
```

Then `gitnexus_detect_changes()` and confirm only intended symbols and flows moved.

- [ ] **Step 4: Measure the result**

```bash
git diff --stat main..refactor -- application/backend
```

Expected: ~8,550 fewer lines of Go.

- [ ] **Step 5: Write the checkpoint**

Append a new note to the Obsidian vault — never overwrite. Record exact HEAD, what was deleted, the gate results, and that Phase 0 changes no canonical behavior.

---

# PHASE 1 — Close the v1 gaps

`docs/V1-DEFINITION-OF-DONE.md` is the spec. It already enumerates every remaining item per unit; this phase does not restate them. What it adds is sequencing, the two P0s in full detail, and the verifier mechanism that is currently blocking every `[x]`.

**Write a detailed per-unit plan when each unit starts.** Phase 0 moves ~8,550 lines; any file:line reference written now would be fiction by the time it is read.

### Status entering Phase 1

| Unit | Status | Note |
|---|---|---|
| G0 migration baseline | `[~]` | All 12 steps done. Blocked only on an independent verifier |
| G1 truthful capability/history | `[~]` | All 7 items done. Same block. One open owner decision: `SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED` |
| G2 shared reorg + Bitcoin | `[~]` | All 7 items done at `ab15757`. Same block. **The DoD's G2 body is stale** — it still lists all seven under "Remaining work" while the 07-30 checkpoint records them addressed. Fix the document as the unit's first act |
| G3 EVM consolidation | `[~]` | 9 items, item 1 is **P0** |
| G4 Tron | `[~]` | 7 items |
| G5 Solana + Token-2022 | `[~]` | 8 items, item 1 is an ADR that must precede code |
| G6 XRPL | `[~]` | 9 items, item 1 is **P0** |
| G7 API/BO | `[~]` | 9 items, gated on G2–G6 |
| G8 custody/security/readiness | `[~]` | 12 items, deliberately ordered |
| G9 final acceptance | `[ ]` | Last |

### Task 13: Unblock `[x]` — stand up the independent verifier

DoD §7 requires that *"an independent verifier inspects the integrated production path and reruns relevant evidence before the coordinator accepts `[x]`."* All three 2026-07-30 checkpoints end with `Independent verifier: NONE`. That single missing role is what holds G0, G1 and G2 — all otherwise complete — at `[~]`.

Subagents make this available now. The 2026-07-29 checkpoint records exactly why it matters: *"An earlier revision of this note said 'Complete: R0, R1, R2'. That was the implementer accepting its own work, which the goal's section 8 does not permit, and a separate verifier then overturned all three."*

- [ ] **Step 1:** Define the verifier contract — a fresh agent with **no session context**, given only the unit's `Done when` clause, the evidence HEAD, and the repo. It re-runs the evidence itself and reports CONFIRMED or REFUTED per clause. It never sees the implementer's reasoning.
- [ ] **Step 2:** Run it against G0, G1 and G2 independently (three agents, no shared context).
- [ ] **Step 3:** Record each verdict in a new appended checkpoint. An agent verdict is a *proposal* to the owner, not an acceptance — DoD §9 reserves human gates, and §7 reserves `[x]` for the coordinator.
- [ ] **Step 4:** For any REFUTED clause, reopen the unit immediately.

### Task 14: G3 item 1 — the EVM two-leg fee-ceiling wedge (P0)

Fully analyzed already. `validateDependentTokenLegEvidence` in `internal/evmsweep/execution_prepare.go` re-proves a two-leg sweep's token leg after the gas top-up settles — a newer balance observation, `min(confirmed effects, node)`, proving the top-up arrived and the token is still there.

It does **not** compare the leg's `max_fee_per_gas_atomic` against a *current* base fee. Its comment argues that is unnecessary because a node refusal routes the leg to the expired-unsent reaper. **That fallback cannot fire.** `exhausted_preparation.go`'s selector requires provably no `evm_sweep_signed_transaction_intents` row and no `evm_sweep_broadcast_attempts` row — and says so itself: *"terminalising it here would abandon real signed bytes."* The refusal happens *after* signing, so the intent exists, the reaper excludes the leg, and the fee hold stays active. It also collides with G3 item 3: once signed bytes exist, release requires confirmation or canonical nonce-consumption proof, never a pre-sign terminal.

Fix: prove the ceiling is usable **before** signing, so the pre-sign terminal stays reachable.

- [ ] **Step 1:** New migration at **version 10** — add `fee_observed_base_fee_atomic` to `evm_sweep_erc20_balance_observations`, which today has block identity and balances but no base fee (unlike `evm_sweep_erc20_plan_legs`, which records the planning-time one). Ship `CHECKSUMS.txt`, sessions-first lock order, wide `pg_catalog` dumps, and more than one guard.
- [ ] **Step 2:** `ObserveERC20Balances` reads `CanonicalHeaderAtHash` for the same block hash it already reads balances at — `ERC20LegPlanningRPC` already exposes it — and persists the base fee.
- [ ] **Step 3:** In `validateDependentTokenLegEvidence`, for `fee_mode = 'eip1559'`, refuse when `max_fee_per_gas_atomic` is below the observed base fee.
- [ ] **Step 4:** Correct the comment. Its arithmetic about ceilings is right; its claim about what happens when the ceiling is breached is not.
- [ ] **Step 5:** **Do not re-quote the fee.** The comment is correct that a ceiling is not a price, and that a higher one is unpayable (the top-up delivered exactly `maximum_fee_atomic`) and unheld.

### Task 15: G6 item 1 — XRPL signed-payload decode (P0)

XRPL production verifies the hash of signed sweep bytes but never decodes and compares the fields. Decode every payload before persistence, recovery and broadcast; compare transaction type, source account, destination, XRP/IOU amount, currency, issuer, fee, sequence and `LastLedgerSequence` against the immutable intent. Compare `NetworkID` only on networks that encode it. Hash equality alone is insufficient.

### Tasks 16+: remaining units

G3 items 2–9 · G4 · G5 (ADR first) · G6 items 2–9 · G7 (after G2–G6) · G8 · G9. Take them in the DoD's stated order: `G0 → G1 → (G2 ‖ G3 ‖ G4 ‖ G5 ‖ G6) → G7 → G8 → G9`.

Two items are worth pulling forward because they are false *release gates* rather than money defects, and a false gate hides everything behind it:

- **G8 item 1** — rollback renders `down -limit 1` where `golang-migrate` requires `down 1`, and the verifier passes it. A rollback that has never worked is worse than none.
- **G8 items 3–4** — readiness checks an old schema capability set and accepts zero recurring lanes, halted or stale scanners, and missing provider health. Phase 2 needs readiness to be truthful, because readiness is how the soak reports whether it is alive.

---

# PHASE 2 — Prove it on public testnets

The DoD's own target: *"repository code-complete and ready to begin a funded, multi-chain testnet soak."* The 2026-07-27 audit is blunter: *"One real deposit→payout cycle per chain on testnet, with funds. Every gap in this document would have been caught by that single exercise."*

**Owner decisions applied:** one chain fully, then replicate. First chain **EVM / Sepolia**.

### What exists

Testnet blockchain rows are already seeded at startup by `internal/constants/db_init.go` — `TronNile`, `EthereumSepolia`, `BSCTestnet`, `BitcoinSignet`, `SolanaDevnet`, `XRPLTestnet`, each with a working explorer URL. Two testnet tokens exist: BSC-testnet USDT (`0x337610d27c682E347C9cD60BD4b3b107C9d34dDd`, 18dp) and **Sepolia USDC** (`0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8`, 6dp). Provisioning already verifies chain-id/genesis before recording an immutable network identity. `internal/ops/cli.go` has `admit-asset` / `enable-asset`, and `docs/runbooks/listing-a-token.md` documents the flow.

### What does not exist

No testnet env surface (`application/deploy/local/compose.yml` sets **zero** chain variables, so every chain boots disabled — a chain is enabled purely by a non-empty mnemonic). No faucet tooling — `grep -ri faucet` returns nothing repo-wide. No way to discover the treasury address for funding. No E2E harness against a live chain: all 1,975 tests use `httptest`, and the tree has **zero** build tags. No CI path for a network-touching suite.

### Task 17: Testnet environment surface

- [ ] Create `application/deploy/testnet/compose.yml` and `testnet.env.reference` covering, per chain: node URL, indexer key, mnemonic, `*_CANONICAL_ENABLED` (now default `true` after Task 4), `*_SWEEP_ENABLED`, `*_OUTBOUND_ENABLED`, confirmations.
- [ ] Ethereum, BSC, XRPL and Bitcoin have **no** node URL default — empty means the chain fails to wire, not "use a public testnet". Set explicit Sepolia values. (Tron Nile and Solana devnet already default correctly.)
- [ ] `EVM_CANONICAL_TERMINAL_VERIFIER=provider_boundary_block` — valid on testnet; only mainnet downgrades it to `NewUnprovableTerminalVerifier`.
- [ ] Add `docker compose -f application/deploy/testnet/compose.yml config` to the DoD §6 gate.

### Task 18: `fiatless treasury-address`

The treasury is derived at mnemonic index 0 and never surfaced, so nothing can fund it. Add an `internal/ops` subcommand printing the derived treasury per network, plus its current balance. Without this the soak cannot start.

### Task 19: The live-chain harness (EVM/Sepolia)

- [ ] Create `internal/livechain/` behind `//go:build livechain`. This is the tree's **first** build tag — without it, `go test ./...` in the `backend` CI job would run network tests unconditionally.
- [ ] Drive everything through the public API, never through internal writers — DoD §3 rule 9: *"Directly seeding production-owned runtime/capability rows, assigning chain fields in a test, or calling a worker directly does not prove reachability."*
- [ ] Sequence: allocate a deposit wallet → print the address → wait for a funded deposit → assert history activation reaches `completed` → assert confirmation progress advances `current/required/remaining` → assert the sweep consolidates to treasury → create a withdrawal → assert settlement and exact accounting.
- [ ] Assert the DoD §5 accounting equations exactly, not aggregate balances: `account consolidation: source custody debit=P; treasury custody credit=P; project economic change=-(F + consumed R)`.
- [ ] Cover both Sepolia native ETH and Sepolia USDC — the ERC-20 leg is what exercises the Task 14 P0.

### Task 20: Replicate to the four remaining families

Per chain: env surface, testnet assets, then the same harness. Notes per family:

- **Tron / Nile** — defaults built in. Needs `TRON_API_KEY` and `TRONSCAN_API_KEY`. **No Nile TRC-20 is seeded** — the `.env.example` sweep-policy example uses a *mainnet* USDT address. Admit one through `admit-asset`/`enable-asset`.
- **Solana / devnet** — zero infrastructure. No devnet SPL mint seeded. Token-2022 needs its superseding ADR (G5 item 1) before any code.
- **XRPL / testnet** — `XRPL_NODE_URL` has no default; use `https://s.altnet.rippletest.net:51234`. Issued-currency lane needs TrustSet activation (G6 item 5).
- **Bitcoin / signet** — heaviest. Needs Bitcoin Core RPC (`BITCOIN_NODE_URL` + user/password) *and* a separate `BITCOIN_HISTORY_INDEX_URL`. All four address forms (BIP44/49/84/86) must be exercised in one consolidation transaction.

### Task 21: Soak and human gates

- [ ] `.github/workflows/testnet-soak.yml` — `workflow_dispatch` + scheduled, gated on `-tags livechain`.
- [ ] Run one to two weeks per the implementation plan, with provider failover, restart and chaos.
- [ ] Record evidence per DoD §9 gate 1 with artifact link, date, environment, responsible operator, independent reviewer and result. **A repo test or agent report cannot complete a human gate.**

---

## Self-review

**Spec coverage.** Phase 0 has no DoD unit — it is the user's addition, and it serves G8 item 10 (*"Remove … family-specific HTTP loopholes or confine them to explicit local/testnet modes"*) and G0 step 5 (*"Remove obsolete tables, functions, views, triggers, indexes, compatibility shims, and seeds"*). It does not remove a v1 requirement: `historybackfill` supersedes `walletsync` for all five families, and `chainsync/*/live` supersedes `tasks/*`, so DoD §2's *"two synchronization paths"* survives intact. Phase 1 maps to G0–G9 one-to-one. Phase 2 maps to DoD §5 and §9 gate 1.

**Known gap, deliberate.** Phase 1 tasks 16+ are named but not decomposed into steps. Decomposing them now would produce file:line references that Phase 0 invalidates. Each unit gets its own plan when it starts, written against the post-Phase-0 tree.

**Two spec defects found while planning, both needing an owner decision, neither blocking Phase 0:**

1. **The DoD's G2 body is stale.** The 2026-07-30 checkpoint records all seven G2 items addressed at `ab15757`; the DoD still lists all seven under "Remaining work" with none of the `>` notes G0 and G1 received. Fix as G2's first act.
2. **The migration-squash reversal is unrecorded.** The 2026-07-28 re-audit states in bold *"Do not squash or rewrite migrations 1–47"*, backed by a measurement — *"20 of 24 consolidation proposals disproved… Proven-safe saving: 21 lines"* — and notes migrations 1–2 were *"published in `devforth/fiatless:latest` (751 pulls), applied by databases in the wild at `version=1`."* G0 then squashed 112 versions into 8. G0 added equivalence proofs and a `legacy-migration-baseline-v0` tag, but nothing in the vault records the owner reversing the earlier decision, and G0's inventory step covers only *local* disposable databases — not published-image installs. **If any deployment from a published image exists, G0's "Done when" is not met.** Worth an explicit owner answer before G0 is verified.
