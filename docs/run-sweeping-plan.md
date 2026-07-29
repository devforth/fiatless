> **SUPERSEDED — this describes endpoints that no longer exist, and a feature
> deliberately out of v1.**
>
> `POST /api/v1/tron/start-sweeping` and
> `POST /api/v1/ethereum/{chain_id}/start-sweeping` were removed: they were
> merchant-facing sweep controls, and ADR 0003 keeps sweep control out of the
> v1 public API on purpose. There is a test asserting the Tron route is neither
> mounted nor classified, and the runtime/OpenAPI parity test asserts neither
> side carries a sweep route, so parity cannot quietly restore one.
>
> Sweeping today is an internal lane driven by scheduled workers, per chain,
> enabled per asset by the audited `fiatless enable-asset -sweep` command.
> Operator visibility lives in the console's read-only resources and in the
> lane-backlog alerts; there is no button that starts a sweep.
>
> Kept because the UX intent may return after v1. Read it as an idea, not as a
> description of this system.

# Plan: "Run Sweeping" button on the AdminForth Sweeping Sessions page

## 1. Goal & desired UX

On the **Sweeping Sessions** list page, add a **Run Sweeping** button (top action bar).
Clicking it opens a popup where the operator:

1. Picks a **blockchain** — only those that actually support sweeping are listed.
2. Picks a **token** on that blockchain *(see Gap A — this step is required by the backend and is not optional)*.
3. Sets a **min amount** threshold.
4. Sets a **target wallet** (destination address) *(see Gap B — needs backend work)*.

On confirm, a new sweeping session is created (status `PENDING`) and the sweep runs in the
background; the new row appears in the list.

---

## 2. What already exists (verified)

### Frontend — AdminForth app: `application/frontend/admin-app/`
- `adminforth: latest`. Resources are plain TS objects; custom UI is Vue 3 (`<script setup>`).
- **Button-in-a-popup pattern already in the repo**: `custom/AddEVMChain.vue` — a `<Dialog>` (afcl)
  with a `#trigger` `<Button>`, `Select`/`Input` fields, a `:buttons` Save/Cancel array, fetches
  options when opened, and POSTs a payload. **This is the template to copy.**
- It is injected via a page injection on the `blockchains` resource:
  `options.pageInjections.list.beforeActionButtons: '@@/AddEVMChain.vue'`
  (`resources/blockchains.ts:16-20`). Our button uses the same slot on `sweeping_sessions`.
- **Two backend-call styles exist:**
  - Raw, **unauthenticated** express proxy to the Go API — `api/fiatless.ts` (`/api/blockchains*`).
  - **Auth-gated** AdminForth endpoint — `api/sweepingFlow.ts` via `admin.express.endpoint({...})`,
    called from the frontend with `callAdminForthApi({ path, method })` from `@/utils`
    (`custom/SweepingSessionFlow.vue:307,491`). **Use this style for a privileged action.**
- The `sweeping_sessions` resource (`resources/sweeping_sessions.ts`) already disables
  create/edit/delete and replaces its show page with `SweepingSessionFlow.vue`. It reads sessions
  straight from `maindb`, so **no Go "list sessions" endpoint is needed** — a new PENDING row shows
  up automatically after a reload.

### Backend — Go API: `application/backend/`
- **Only Tron and EVM support sweeping.** Bitcoin, Solana, XRPL have **no** sweeping route.

| Chain | Endpoint | Body | Response |
|---|---|---|---|
| Tron | `POST /api/v1/tron/start-sweeping` | `{ token_id, min_amount }` | `{ session_id }` |
| EVM (ETH/BSC/dynamic) | `POST /api/v1/ethereum/{chain_id}/start-sweeping` | `{ token_id, min_amount }` | `{ session_id }` |

  - Tron: `internal/routes/tron/routes.go:224` (handler), `types.go:32-43` (DTOs).
  - EVM: `internal/routes/ethereum/routes.go` (`StartSweeping`, ends ~`:333`), `types.go:40-52`.
    `{chain_id}` is the **numeric** EVM chain id; the handler resolves a manager via
    `registry.GetEVMManager(request.ChainID)` (`routes.go:49,339`).
- **`min_amount`** is `*decimal.Decimal`, **human-readable token units** (e.g. `10.5` = 10.5 USDT),
  compared directly against the ledger balance (`tasks/tron/sweeping.go:80`,
  `tasks/ethereum/sweeping.go:71`). It is **required** (both handlers reject a nil `MinAmount`).
- **Session model** `internal/models/models.go:178-187`: `ID, WalletMetaID, TokenID,
  MinAmountThreshold, CreatedAt, UpdatedAt, Status, Meta *datatypes.JSON`.
  Statuses: `PENDING, RUNNING, COMPLETED, FAILED, CANCELLED` (`models.go:168-176`).
  **`Meta` is a free-form jsonb column** — we can store the target wallet there with **no migration**.
- **Token taxonomy**: tokens belong to a blockchain (`Token.BlockchainID`), carry `Decimals`,
  `ContractAddress` (nil ⇒ native coin), `Type`, `Symbol` (`models.go:94-109`). Native coin is just
  a token row with `ContractAddress == nil`, so a single token picker covers native + tokens.
- **Resolving the numeric EVM chain id** (needed to build the EVM URL):
  - Seeded **Ethereum**: `1` mainnet / `11155111` Sepolia (`internal/app/chains/evm.go:208-216`).
  - Seeded **BSC**: `56` mainnet / `97` testnet (`evm.go:218-226`).
  - **Dynamic** EVM: stored in `Blockchain.Meta.chain_id`, and also encoded in
    `Chain.Code = "evm-<chainId>"` (`internal/routes/blockchains/routes.go` CreateEVMChain;
    `evm.go:161`). `Network` for these rows is the literal `"EVM"`.
- **Chain kind** is best read from the logical parent `Chain.Code` (`models.go:80-92`,
  `Blockchain.ChainID → Chain`). Confirm the exact seed codes in `internal/constants/coins.go`
  (expected: `tron`, `ethereum`, `bsc`, and `evm-<id>` for dynamic).

---

## 3. Gaps vs. the requested UX (decisions needed)

> **Gap A — token selection is mandatory → DECIDED: add a Token picker.** Sweeping is **per token**
> (`token_id` is required by both backends), so the popup needs blockchain → **token** → min amount →
> target. ("Sweep every token in one session" would be a larger backend change and is out of scope.)

> **Gap B — target wallet is not supported by the backend → DECIDED: build it (Phase 0).** Both chains
> currently **hardcode the destination to the main wallet** (Tron `routes.go:270` passes `*mainWallet`;
> EVM `routes.go` passes `mainWallet`; tasks send to `t.mainWallet.GetAddress()` at
> `tasks/tron/sweeping.go:116,127` and `tasks/ethereum/sweeping.go:87,89`). Phase 0 adds a
> `target_wallet` that is an **arbitrary external address** — validate address *format* for the chain
> only; do **not** require it to be a wallet we own/derive.

> **Gap C — who can run it → DECIDED: superadmin only.** Mirror `allowedForSuperAdmin`
> (`resources/sweeping_sessions.ts:5-11`); enforce in the `/start_sweeping` BFF endpoint.

> **Gap D — dynamically-added EVM chains have NO tokens (not even native).** The 6 built-in chains each
> seed a native token per network (`constants/coins.go:67-110` → `db_init`), so "every chain has a
> native token" holds for them. But `CreateEVMChain` (`routes/blockchains/routes.go`) creates only a
> `Chain` + `Blockchain` row — **no coin/token** — so a chain added via "Add EVM Chain" appears in the
> picker with an empty token list and can't be swept (native sweeping also needs a native token row for
> its `token_id`). **✅ FIXED** — `CreateEVMChain` now seeds the native coin + token, using the real
> `nativeCurrency` (name/symbol/decimals) and `slip44` from the chain source (previously dropped on
> ingest), with an 18-decimal fallback. The BFF still hides any chain with zero tokens as a safety net.

---

## 4. Architecture / data flow

```
RunSweeping.vue  (afcl Dialog + Button + Select/Input)
   │  callAdminForthApi (auth cookie, same-origin)
   ├── GET  /sweeping_options                 → list sweepable chains + their tokens
   └── POST /start_sweeping {blockchainId, tokenId, minAmount, targetWallet}
                │  (admin BFF: validate + superadmin check + resolve kind/chainId)
                │  fetch FIATLESS_BASE_URL ...
                ├── tron: POST /api/v1/tron/start-sweeping            {token_id,min_amount,target_wallet}
                └── evm:  POST /api/v1/ethereum/{chainId}/start-sweeping {token_id,min_amount,target_wallet}
                                  → { session_id }
```

The new **admin BFF** (`api/sweeping.ts`) centralizes the messy "which chains, which numeric id,
which tokens" logic and keeps the Vue component thin — same separation as `api/sweepingFlow.ts`.

---

## 5. Implementation phases

### Phase 0 — Backend: configurable target wallet + native-token invariant

> Per `CLAUDE.md`: run `gitnexus_impact({target, direction:"upstream"})` on each symbol below before
> editing, and `gitnexus_detect_changes()` before committing. All of these are on the money path;
> blast radius is small (each task constructor has exactly one route caller), but treat as HIGH care.

**Semantics to preserve (important):** the *destination* (target) is decoupled from the *fee/funder*
wallet, which must stay the **main wallet** (it signs the gas-funding transfers and is the only
controlled key). Leftover native gas (TRX/ETH) returns to the **main/fee wallet**, never the target.
Default `target_wallet == ""` ⇒ main wallet (backward compatible).

1. **Tron**
   - `internal/routes/tron/types.go`: add `TargetWallet string \`json:"target_wallet,omitempty"\`` to
     `StartSweepingRequestBody`.
   - `internal/routes/tron/routes.go:224` `StartSweeping`: parse target via
     `address.NewTronAddressFromBase58` (default to `mainWallet` address if empty); set it on
     `SweepingSession.Meta` (`{"target_wallet": "<addr>"}`); pass the **target address** as the
     destination to `CreateTronSweepingTask`, keeping `mainWallet` as the `trxHolder`/fee wallet.
   - `internal/tasks/factory.go:95` `CreateTronSweepingTask` + `internal/tasks/tron/sweeping.go:27`
     `NewSweepingTask` / `SweepingTask`: introduce a `targetAddress *address.TronAddress` field,
     separate from the existing fee/main wallet. Replace destination uses
     `t.mainWallet.GetAddress()` at `sweeping.go:116,127` with `targetAddress`. Re-evaluate the
     `trxHolder == main` half-split (`:100`) and leftover-sweep (`:159-160`) against the **fee wallet**,
     not the destination (leftover TRX → fee/main wallet).
2. **EVM**
   - `internal/routes/ethereum/types.go:40`: add `TargetWallet` to `StartSweepingRequestBody`.
   - `internal/routes/ethereum/routes.go` `StartSweeping`: parse/validate an Ethereum address
     (default main); persist in `Meta`; pass target to `CreateEVMSweepingTask`.
   - `internal/tasks/factory.go:73` `CreateEVMSweepingTask` + `internal/tasks/ethereum/sweeping.go:26`
     `NewSweepingTask`: add `targetAddress`; replace `t.mainWallet.GetAddress()` at
     `sweeping.go:87,89` with it; keep `mainWallet` as the gas funder. **Verify the EVM gas-funding
     model first** and mirror the Tron decoupling.
3. **Validation**: target is an **arbitrary external address** — validate *format* only (Tron base58
   via `address.NewTronAddressFromBase58`; EVM hex/checksum via the existing eth address parser). Do
   **not** require ownership. Empty ⇒ default to main wallet. Reject malformed before any broadcast.
4. **Native-token invariant (Gap D) — ✅ DONE.** Plumbed `nativeCurrency` + `slip44` through the chain
   source → request DTO → `AddEVMChain.vue` → `CreateEVMChain`, which now idempotently seeds the native
   **coin** (id from `evm-<chainId>-native`) and native **token** (`ContractAddress == nil`,
   `Type = Native`, real decimals w/ 18 fallback) and persists `slip44` in `Blockchain.Meta` (the
   dynamic EVM manager already reads it for the BIP44 coin type). Every chain now has ≥1 token.
5. **Display (optional polish)**: in `api/sweepingFlow.ts:69`, prefer `session.meta.target_wallet`
   over `walletMeta.main_wallet` as the displayed destination, so the flow panel shows the real target.

### Phase 1 — Admin BFF endpoints (`application/frontend/admin-app/api/sweeping.ts`)

Create `initSweepingApi(admin)` and call it from `index.ts` next to `initSweepingFlowApi(admin)`
(`index.ts:16,121`). Use `admin.express.endpoint` (auth-gated).

**`GET /sweeping_options`** — list sweepable blockchains + their tokens.
```ts
// pseudo
const blockchains = await admin.resource("blockchains").list([], 1000);
const chains      = await admin.resource("chains").list([], 1000);   // for Chain.Code → kind
const codeById = new Map(chains.map(c => [c.id, c.code]));

function classify(bc) {
  const code = codeById.get(bc.chain_id) ?? "";
  if (code === "tron") return { kind: "tron" };
  if (code === "ethereum") return { kind: "evm", evmChainId: bc.network === "MAINNET" ? 1 : 11155111 };
  if (code === "bsc")      return { kind: "evm", evmChainId: bc.network === "MAINNET" ? 56 : 97 };
  const m = /^evm-(\d+)$/.exec(code);                 // dynamic EVM
  if (m) return { kind: "evm", evmChainId: Number(m[1]) };
  return null;                                        // bitcoin/solana/xrpl ⇒ unsupported
}
// for each supported bc: tokens = admin.resource("tokens").list([Filters.EQ("blockchain_id", bc.id)])
```
Response:
```jsonc
{ "blockchains": [
  { "id":"<uuid>", "name":"Tron", "network":"MAINNET", "kind":"tron", "evmChainId":null,
    "logoUrl":"...",
    "tokens":[ {"id":"<uuid>","symbol":"USDT","name":"Tether","decimals":6,
                "contractAddress":"T...","type":"TRC20","isNative":false} ] } ] }
```

**`POST /start_sweeping`** — validate + proxy.
```jsonc
// body: { "blockchainId":"<uuid>", "tokenId":"<uuid>", "minAmount":"10.5", "targetWallet":"T..." }
```
- Reject if `adminUser.dbUser.role !== "superadmin"`.
- Re-fetch the blockchain, re-`classify()` (never trust client for kind/chainId), confirm the token
  belongs to that blockchain, `minAmount > 0`, target present (or allow empty per Option B2).
- Build URL from kind: tron → `/api/v1/tron/start-sweeping`; evm → `/api/v1/ethereum/${evmChainId}/start-sweeping`.
- `fetch(FIATLESS_BASE_URL + url, { method:"POST", body: JSON.stringify({ token_id, min_amount:String(minAmount), target_wallet }) })`.
- Return `{ sessionId }` or `{ error }` (surface the Go error body on non-2xx).

### Phase 2 — Admin UI component (`custom/RunSweeping.vue`)

Copy the structure of `custom/AddEVMChain.vue`. Imports: `Dialog, Button, Select, Input` from `@/afcl`;
`callAdminForthApi` from `@/utils`; `useAdminforth` from `@/adminforth` (toasts).

- `#trigger`: `<Button icon="tdesign:swap">Run Sweeping</Button>`.
- `openDialog()` → `callAdminForthApi({ path:'/sweeping_options', method:'GET' })`; store list.
- Fields, in order:
  - **Blockchain** `Select` — `label: \`${b.name} (${b.network})\``, `value: b.id`. On change: reset token,
    repopulate token options from the selected blockchain's `tokens`.
  - **Token** `Select` (disabled until a blockchain is chosen) — `label: \`${t.symbol}\` (+ native badge)`,
    `value: t.id`. Surface `decimals`/contract as helper text.
  - **Min amount** `Input` (numeric) — required, `> 0`. Label the units as the token symbol.
  - **Target wallet** `Input` (text) — address; (Option B2: prefill + `disabled` with the main wallet).
- Save button (`:buttons`): client-validate, then
  `callAdminForthApi({ path:'/start_sweeping', method:'POST', body:{ blockchainId, tokenId, minAmount, targetWallet } })`.
  On success → toast + refresh list (`window.location.reload()`, matching `AddEVMChain.vue:117`).
  On error → keep dialog open, show the returned message.

### Phase 3 — Wire-up & polish
- `resources/sweeping_sessions.ts`: add to `options.pageInjections`:
  ```ts
  list: { beforeActionButtons: "@@/RunSweeping.vue" },
  ```
- Disable Save while in-flight; basic address-shape hint per chain.
- Optional: address validation via the existing Go `validate-address` endpoints
  (e.g. `POST /api/v1/tron/validate-address`, `routes/tron/routes.go:64`) before submit.

---

## 6. Files touched (summary)

| Area | File | Change |
|---|---|---|
| UI | `frontend/admin-app/custom/RunSweeping.vue` | **new** — button + popup |
| UI | `frontend/admin-app/resources/sweeping_sessions.ts` | add `list.beforeActionButtons` injection |
| BFF | `frontend/admin-app/api/sweeping.ts` | **new** — `/sweeping_options`, `/start_sweeping` |
| BFF | `frontend/admin-app/index.ts` | import + call `initSweepingApi(admin)` |
| BFF (polish) | `frontend/admin-app/api/sweepingFlow.ts` | show `meta.target_wallet` as destination |
| Backend (Phase 0) | `backend/internal/routes/tron/{types,routes}.go` | accept + validate `target_wallet`, persist in `Meta` |
| Backend (Phase 0) | `backend/internal/routes/ethereum/{types,routes}.go` | same for EVM |
| Backend (Gap D ✅) | `backend/pkg/blockchains/evm/chainsource/provider.go` | keep `nativeCurrency` + `slip44` (were dropped) |
| Backend (Gap D ✅) | `backend/internal/routes/blockchains/{types,routes}.go` | accept native fields; `CreateEVMChain` seeds native coin + token, persists `slip44` |
| UI (Gap D ✅) | `frontend/admin-app/custom/AddEVMChain.vue` | send `native_*` + `slip44` from the selected chain |
| Backend (Phase 0) | `backend/internal/tasks/factory.go` | thread `targetAddress` into both task ctors |
| Backend (Phase 0) | `backend/internal/tasks/tron/sweeping.go` | destination = target; fee/leftover stay on main |
| Backend (Phase 0) | `backend/internal/tasks/ethereum/sweeping.go` | destination = target; funder stays main |

---

## 7. Testing

- **Backend (Phase 0):** unit-test address parsing/default; `go build ./... && go vet ./...`; run
  `internal/routes/...` tests. Manually start a Tron USDT sweep with an explicit target and confirm
  tokens land at the target while gas funding + leftover stay on main.
- **BFF:** `/sweeping_options` returns only Tron+EVM with correct `evmChainId` for ETH mainnet (1),
  Sepolia (11155111), BSC (56/97), and a dynamic `evm-<id>`; excludes BTC/SOL/XRPL.
  `/start_sweeping` rejects non-superadmin, foreign token, bad amount.
- **UI:** popup loads chains, token list reacts to blockchain change, validation blocks empty fields,
  success refreshes the list and the new `PENDING` row is visible. Use the testnet `MODE` badge env.

---

## 8. Resolved decisions
1. **Target wallet:** implement backend support now (Phase 0). ✔
2. **Target wallet scope:** arbitrary external address; validate format only, no ownership check. ✔
3. **Run permission:** superadmin only, enforced in `/start_sweeping`. ✔
4. **Token step:** mandatory token picker (Gap A). ✔
5. **Zero-token chains:** fixed at the source — `CreateEVMChain` seeds a native token (Gap D); the BFF
   still hides any chain that somehow has zero tokens. ✔
6. **Chain.Code values (confirmed, `internal/constants/chains.go:40-50`):** sweepable → `tron`,
   `ethereum`, `bsc`, dynamic `evm-<chainId>`; **not** sweepable → `bitcoin`, `solana`, `xrpl`.
   `classify()` in §5 already matches. ✔
