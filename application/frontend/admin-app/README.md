## Starting the application

Install dependencies:

```bash
npm ci
```

Migrate the database:

```bash
npm run migrate:local
```

Copy `.env.local.example` to `.env.local` and fill it in (it stays untracked), then start the server:

```bash
npm run dev
```

## Deployment

The console ships in the one Fiatless image, the `omnibus` target of
[application/deploy/Dockerfile](../../deploy/Dockerfile), built from the
repository root:

```bash
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless .
```

`docker run fiatless console` runs the console alone. The image carries its SPA
built, with and without the assistant, so a start installs and builds nothing. The production composition and its settings are in
[the production deploy runbook](../../../docs/runbooks/production-deploy-and-rollback.md).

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
[Too many failed sign-ins](../../../docs/runbooks/console-access.md#too-many-failed-sign-ins).

Lost authenticator: a security admin opens the account under Users and clicks
**Reset two-factor**. The reset is audited and signs the account out, and it
sets up a new authenticator at its next sign-in. Nobody can reset their own.

When the console cannot open it (the last security admin lost theirs, a lost
password with nobody to set one, full access saved away), use the database
doors in [the console access runbook](../../../docs/runbooks/console-access.md).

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
| Wallets | `wallets` (the HD derivation table) | `wallets` | `wallets/*` | — |
| Networks | `blockchains` | `blockchains` | `networks/*`, `chain-logo/*` | `/networks/*` |
| Transactions | `wallet_transactions` | `wallet_transactions` | `transactions/*` | `/transactions` |
| Assets | `coins` | `coins`, `chain_assets` | `coins`, `deployments`, `catalog` | `/coins`, `/assets` |
| Cases | `/cases` | `outbound_reconciliation_cases`, `outbound_canonical_reorg_cases`, `deposit_gaps`, `treasury_incidents`, `unrequested_arrival_incidents` | `deposit-gaps/*`, `treasury-incidents/*`, `unrequested-arrivals` | `/admin/deposit-gaps/*`, `/admin/transactions/*` |
| Outgoing (a Cases tab) | `/cases?tab=outgoing` | `outbound_reconciliation_cases`, `outbound_canonical_reorg_cases` | — | — |
| Set-aside item, Return | `custom:lane_items.return` | `lane_item_quarantine` | `set-aside-items/*` | — |
| Set your password (a sign-in step) | `/set-password` (`firstPassword.ts`) | `admin_users.password_change_required`, `first_password_expires_at` | `/admin/adminapi/v1/first-password` | — |
| Prices | `/rates` | `market_rate_source_states`, `market_rate_observations` | `rates`, `rates/sources` | `/rates`, `/admin/rates/sources` |
| Webhooks | `/webhooks` | (the backend's) | `webhooks/*` | `/webhook-endpoints/*`, `/webhook-deliveries/*` |
| Payout approval | `/payout-approval` | (the backend's) | `payout-approval` | `/admin/payout-approval` |
| Audit log | `audit_events` | `audit_events` | — | — |
| Users, Roles | `admin_users`, `admin_roles` | `admin_users`, `admin_roles` | — | — |
| Action (in the role matrix) | a `custom:<door>` key | — | the audited route behind a button | — |

In code, a "door" is an audited console route (`api/route.ts`), and a "lane" is a family's payout or sweep worker; neither
word appears on screen.

## Documentation

- [Customizing AdminForth Branding](https://adminforth.dev/docs/tutorial/Customization/branding/)
- [Custom Field Rendering](https://adminforth.dev/docs/tutorial/Customization/customFieldRendering/)
- [Hooks](https://adminforth.dev/docs/tutorial/Customization/hooks/)
- [Custom Pages](https://adminforth.dev/docs/tutorial/Customization/customPages/)
