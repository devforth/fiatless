# Fiatless console

The operator console of Fiatless: an [AdminForth](https://adminforth.dev) app that reads the Fiatless database as the
`fiatless_admin` role and acts through the Fiatless api. MIT licensed, as the whole repository
([LICENSE](../../../LICENSE)).

## Run it locally

It needs Node 26 (`.nvmrc`) and Docker. From the repository root, start the demo stack's database, the migrations
(`fiatless migrate`, the stack's `migrate` job) and the api:

```bash
docker compose -f application/deploy/local/compose.yml up -d --build --wait fiatless
```

Then, in this directory, copy `.env.local.example` to `.env.local` and fill it in as its comments say: the stack's
database CA and `fiatless_admin` password, and `FIATLESS_API_KEY=fiatless-local-admin-key`, the console key the
stack's api accepts, or the pages that call the api answer 503. It stays untracked. Start the console on
http://localhost:3500/admin:

```bash
npm ci
npm run dev
```

## Layout

| Path | What it holds |
|---|---|
| `src/index.ts` | The server: AdminForth's configuration, the pages, the menu and the start |
| `src/*.ts` | Sign-in (two-factor, first password, lockout, login limit), permissions, audit, sessions, security headers |
| `src/api/` | The console's own routes (`/admin/api/...`): the reads, and one audited route per write |
| `src/resources/` | One AdminForth resource per table |
| `custom/pages/` | The pages AdminForth routes to (`@@/pages/...`) |
| `custom/components/` | The components the pages and resources use |
| `custom/lib/` | Browser-only helpers |
| `custom/shared/` | What the browser and the server both load: request shapes, words, codes |
| `custom/standin/` | What the component tests mount instead of the SPA's own modules |
| `custom/skills/` | The skill the assistant and AI clients load over MCP |
| `custom/package.json` | The SPA packages AdminForth installs at its lock's versions: icon packs and vue-i18n |

Each test sits beside what it tests (`*.test.ts`).

## Checks

```bash
npm run lint       # Prettier's check, then ESLint
npm run format     # Prettier rewrites the files
npm run typecheck  # tsc over src/, vue-tsc over custom/
npm test           # every *.test.ts
npm run bundle     # the SPA, as the image builds it
```

CI runs all but `format` ([ci.yml](../../../.github/workflows/ci.yml), job `admin`) and the end-to-end scripts below
(job `console-e2e`).

## End-to-end scripts

These run outside `npm test`, each against something real:

| Script | What it proves | Run by |
|---|---|---|
| `src/seedRoles.e2e.ts` | An emptied seeded role stays empty across a restart | `TestAnEmptiedSeededRoleStaysEmptyAcrossAConsoleRestart` (Go, `internal/schemarules`) |
| `src/receive.e2e.ts` | Receive answers each seeded role over HTTP | `TestTheReceiveDoorAnswersEachSeededRoleOverHTTP` (Go, `internal/schemarules`) |
| `src/mcp.e2e.ts` | An AI client answers each role as the console does, OAuth sign-in, and each way a connection ends | `TestAnAIClientAnswersEachRoleAsTheConsoleDoes` (Go, `internal/schemarules`) |
| `src/assistantCap.e2e.ts` | Ten questions sent at once pass the assistant's daily cap one at a time | `TestTheAssistantCapAdmitsOneOfTenQuestionsSentAtOnce` (Go, `internal/schemarules`) |
| `src/assistant.e2e.ts` | The assistant per role and under prompt injection, against the image | `npm run e2e:assistant` |

`npm run e2e:database` runs the Go tests above ([console-e2e.sh](../../../.github/ci/console-e2e.sh)) and fails when
one skips. Each skips unless `FIATLESS_CONSOLE_NODE_BIN` names a directory whose `node` is Node 26 with this
directory's `node_modules` installed; [.github/ci/console-node](../../../.github/ci/console-node/node) is one, running
`CONSOLE_NODE_IMAGE`, the Node image `ci.yml` pins. They need Docker, or the shared test server
(`scripts/test-postgres.sh`), and Go and jq on `PATH`:

```bash
export CONSOLE_NODE_IMAGE=$(sed -n 's/^ *CONSOLE_NODE_IMAGE: *//p' ../../../.github/workflows/ci.yml)
FIATLESS_CONSOLE_NODE_BIN=$PWD/../../../.github/ci/console-node npm run e2e:database
```

`npm run e2e:assistant` needs Docker and `ASSISTANT_E2E_IMAGE`, the image built from this tree:

```bash
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless:e2e .   # from the repository root
ASSISTANT_E2E_IMAGE=fiatless:e2e npm run e2e:assistant
```

## Vendor patches

Where AdminForth or a plugin has no hook or option for what the console needs, the console works around it. Each row
goes when its package makes the change "Goes when" names; an upgrade of that package checks its line here first.

| Package | Replaced | Where | Why | Goes when |
|---|---|---|---|---|
| `@adminforth/two-factors-auth` | `cookieService.setTotpTemporary` | `src/twoFactor.ts` | The pending token names the password its step checked | A password change ends a sign-in at its second step |
| `@adminforth/two-factors-auth` | `totpService.saveSecret` | `src/twoFactor.ts` | Enrolment writes only an empty slot (`ENROL_SQL`), never over a factor on record | Setup refuses to replace a factor already on record |
| `@adminforth/two-factors-auth` | The confirm-login endpoint's handler | `src/twoFactor.ts` | Tries per account and the lock; a code passes only once its step is spent in the database | A hook keeps used code steps in the app's own store, and the per-account limit covers setup and reports a lock |
| `@adminforth/two-factors-auth` | `setupEndpoints` | `src/twoFactor.ts` | Only the sign-in's own routes: step-up and passkey routes check codes outside the per-account limit | Step-up and passkey routes can be left out |
| `@adminforth/user-sessions` | `setupEndpoints` | `src/sessionStore.ts` | Each revoke is an audited door, and no account signs out one that outranks it | A hook around each revoke, and the target account passed to `canManageOtherUsersSessions` |
| `@adminforth/agent` | `AgentToolProvider.prototype.open` | `src/assistant.ts` | The assistant gets only the allowed base tools | An option chooses the assistant's base tools |
| `adminforth` | `codeInjector.runPackageManagerShell` | `src/spaBundle.ts` | A production start never runs npm | An option refuses a start whose SPA was built for something else |
| `adminforth` | `codeInjector.allComponentNames` (one entry) | `src/assistant.ts` | The chat loads only when it renders | A global injection can load only when it renders |
| `@adminforth/mcp` | `openConnection` and `sessionContext` | `src/mcp.ts` | Each connection's tools pass a fence: the assistant's only `ASSISTANT_TOOLS` inside a turn, each read audited; an AI client's the console's tools but the closed ones, each call rate-limited and audited before it runs | An option chooses a connection's tools and wraps its calls |
| `@adminforth/mcp` | The OAuth server's `serverReadOnly` | `src/mcp.ts` | A sign-in reads only; full access is given on the AI clients page, after its warning | The consent page can show the app's own warning before full access |
| `adminforth` | `options.bulkActions` ("Delete checked") | `src/index.ts` | No list offers a delete that runs every row's hooks at once and shows one refusal; `allowedActions.delete` cannot hide the button | Delete checked deletes one row at a time and shows each refusal, or can be left out |
| `adminforth` | The SPA packages it installs | `custom/package.json` | Icon packs and vue-i18n at locked versions: it installs every plugin's packages in one npm install, icon packs at their newest | Each plugin's packages install from its own lock, icon packs at exact versions, and the SPA's own vue-i18n is 11.4.27 or later |
| `adminforth` | Style keys that contain "Main" | `src/theme.ts` | Dropped: it strips "Main" from anywhere in a key, so such a token is never set | Only a trailing "Main" is stripped |
| `adminforth` | No bound on a read (`readBoundsGuard`) | `src/permissions.ts` | Every list, show and dropdown read takes at most 1000 rows, 1000 filter values and 16384 characters | An option bounds a read's rows and filter size |
| `adminforth` (the SPA's router) | `router.back` | `custom/vue-uses.ts` | Back from a deep link, and a view the role may not open, land on the page's list, not outside the console | Cancel and a refused view go to the page's list |

## Deployment

The console ships in the one Fiatless image, the `omnibus` target of
[application/deploy/Dockerfile](../../deploy/Dockerfile), built from the
repository root:

```bash
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless .
```

`docker run fiatless console` runs the console alone. The image carries its SPA
built, with and without the assistant, so a start installs and builds nothing.
The production composition and its settings are in
[Deploy](../docs-site/operate/install/deploy.md).

Running an install, connecting its nodes and answering its alerts: [Operator docs](../docs-site/operate/index.md);
what the console is and why it reads the database itself: [Architecture](../docs-site/operate/architecture/index.md).

## Two-factor sign-in

Every account signs in with its password and a code from an authenticator app.
There is no skip. An account with no authenticator, the bootstrap account
included, sets one up at its next sign-in.

A new or changed password needs at least 12 characters, with an uppercase
letter, a lowercase letter and a digit. A shorter one set earlier still signs
in until it is changed. A first password, the one the first start prints or
one an administrator gave a new account under Users, only sets the account's
own at its first sign-in. The printed one stops working 24 hours after it was
printed if nobody used it, and a start after that prints a new one.

Wrong passwords slow sign-in down. A browser that completed a sign-in to the
account in the last 30 days is never held by guesses made elsewhere. Any other
browser can be held for as long as someone keeps guessing at the account. See
[Too many failed sign-ins](../docs-site/operate/run/access.md#too-many-failed-sign-ins).

Lost authenticator: a security admin opens the account under Users and clicks
**Reset two-factor**. The reset is audited and signs the account out, and it
sets up a new authenticator at its next sign-in. Nobody can reset their own.

When the console cannot open it (the last security admin lost theirs, a lost
password with nobody to set one, full access saved away), use the database
doors in [Access](../docs-site/operate/run/access.md#database-doors).

## Glossary

The screen speaks the operator's words; the code and the database keep older names. One row per word on screen:

| On screen | Resource or page | Table | Console routes (`/admin/api/...`) | Backend API |
|---|---|---|---|---|
| Home | `/overview` | several reads | `overview/*`, `holdings`, `treasury` | `GET /admin/treasury`, `GET /balances` |
| Receive | `/receive` | `wallet_meta` (the treasury) | `receive/*` | `GET /assets` |
| Payments | `payments` | `customer_payments` | — | — |
| Payouts | `withdrawals` (kind `payout`) | `withdrawals` | `withdrawals/*` | `/payouts`, `/admin/payouts/*` |
| Sweep, Gas top-up | `withdrawals` (kind `sweep`, `gas_top_up`) | `withdrawals` | `sweeps/*` | `/sweeps/*` |
| Customers | `deposit_wallets` | `deposit_wallets` | `deposit-wallets/*` | `/wallets` |
| Networks | `blockchains` | `blockchains` | `networks/*`, `chain-logo/*` | `/networks/*` |
| Transactions | `wallet_transactions` | `wallet_transactions` | `transactions/*` | `/transactions` |
| Assets | `coins` | `coins`, `chain_assets` | `coins`, `deployments`, `catalog` | `/coins`, `/assets` |
| Cases | `/cases` | `outbound_reconciliation_cases`, `deposit_gaps`, `treasury_incidents` | `deposit-gaps/*`, `treasury-incidents/*` | `/admin/deposit-gaps/*` |
| Outgoing (a Cases tab) | `/cases?tab=outgoing` | `outbound_reconciliation_cases` | — | — |
| Set-aside item, Return | `custom:lane_items.return` | `lane_item_quarantine` | `set-aside-items/*` | — |
| Retry (a failed history) | `custom:lane_items.return` | `wallet_meta`, `deposit_wallets` | `wallets/*` | `/admin/wallets/*` |
| Set your password (a sign-in step) | `/set-password` (`src/firstPassword.ts`) | `admin_users.password_change_required`, `first_password_expires_at` | `/admin/adminapi/v1/first-password` | — |
| Prices | `/rates` | `market_rate_source_states`, `market_rate_observations` | `rates`, `rates/sources` | `/rates`, `/admin/rates/sources` |
| Webhooks | `/webhooks` | (the backend's) | `webhooks/*` | `/webhook-endpoints/*`, `/webhook-deliveries/*` |
| Held payments | `/held-payments` | `payment_holds` | `held-payments/*` | `/admin/held-payments/*` |
| Payout approval | `/payout-approval` | (the backend's) | `payout-approval` | `/admin/payout-approval` |
| Audit log | `audit_events` | `audit_events` | — | — |
| Users, Roles | `admin_users`, `admin_roles` | `admin_users`, `admin_roles` | — | — |
| Action (in the role matrix) | a `custom:<door>` key | — | the audited route behind a button | — |

In code, a "door" is an audited console route (`src/api/route.ts`), and a "lane" is a family's payout or sweep worker; neither
word appears on screen.
