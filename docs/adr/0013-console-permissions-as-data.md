# ADR 0013: Console permissions are data; the vocabulary is code

- Status: accepted
- Date: 2026-09-12
- Supersedes: the interim role matrix recorded in `admin-app/roles.ts` (owner decision, 2026-09-08: "don't think about permissions for now")
- Schema: migration 19, `19_console_roles_carry_their_own_permissions`
- Code: `admin-app/permissions.ts`, `seedRoles.ts`, `lockout.ts`, `resources/admin_roles.ts`, `custom/can.ts`, `custom/RolePermissions.vue`, `custom/rolePermissions.ts`
- Tests: `admin-app/permissions.test.ts`, `custom/rolePermissions.test.ts`, `internal/repositories/admin_console_boundary_test.go`
- Related: ADR 0001 (API key scopes, which this does not touch)

## Context

The console's authorization matrix was three role names and ten action names
compiled into `roles.ts`, with a `GRANTS` object between them and the same three
names pinned in the database by `ck_admin_users_role`. Changing who may queue a
withdrawal meant editing TypeScript, rebuilding the image, and deploying. The
owner had deferred a finer model and, in the meantime, `security_admin` held
every action so that the single bootstrap account could use the doors built for
it.

Four things were wrong beyond the deployment coupling, and all four were
invisible from the file that claimed to hold the policy:

1. **No sidebar gating.** `index.ts` set no `menu[].visible` anywhere, so every
   role saw every entry, including Users, and learned it was refused by
   clicking.
2. **No frontend check.** Six injected panels received `adminUser` and ignored
   it, so a read-only operator could fill in an entire withdrawal form and be
   refused at submit. The seventh, `ConfirmationPolicyPanel.vue`, compared
   `adminUser.dbUser.role` to the literal `"security_admin"` under a comment
   saying it mirrored `roles.ts` — a second copy of the policy, kept in step by
   hand.
3. **One blanket read.** `console.read` granted every read route and every
   resource list at once. There was no way to express an auditor who sees
   transaction flow but not the counterparty addresses in it.
4. **Nothing gated at the column.** Destination addresses, deposit addresses
   and transaction counterparties were ordinary columns.

The instruction was to rework this the way the betbolt console does it. That
console was measured rather than assumed: a role string per account, an
`admin_roles` row holding a JSON list of permission ids, a per-user tri-state
override map, namespaced keys (`user:edit`, `page:/balances`,
`custom:finance.view_withdrawals`, `field:user.email`), boot-time wrapping of
`allowedActions`, menu visibility from a snapshot computed in
`adminUserAuthorize`, and a checkbox-matrix editor. Three of its properties were
deliberately **not** adopted, each for a reason stated below.

## Decision

**A role is a row. The permission vocabulary is code.**

`admin_roles(name, label, permissions jsonb, created_at)` holds the grants;
`admin_users.role` references it by foreign key, `ON UPDATE CASCADE ON DELETE
RESTRICT`, replacing the three-literal CHECK. A security administrator creates,
edits and deletes roles from the console.

The catalog of keys is **derived at boot** from the console's own registered
AdminForth configuration, in `catalogOf`. It is not a table. A key means
something only where a line of code asks for it — `wallets:list` matters because
the wallets resource's list gate reads it — so a catalog table would admit rows
that grant nothing. In the console this was modelled on, that table is also
itself ungated CRUD: any authenticated administrator can reach
`/resource/roles_permissions` and edit the permission catalog. Deriving it
instead buys two properties: a resource registered next year appears in the
matrix the day it is registered, and every permission the UI can tick is one the
code actually checks.

Four namespaces, betbolt's spelling:

| shape | example | what it gates |
|---|---|---|
| `<resourceId>:<action>` | `wallets:list` | one of a resource's six AdminForth actions |
| `page:<path>` | `page:/rates` | a console page that is not a resource |
| `custom:<door>` | `custom:withdrawals.create` | a backend door the console proxies |
| `field:<resourceId>.<column>` | `field:withdrawals.destination_address` | a column whose value is withheld |

`*` is every key. A `page:` key is the weakest of the four and the ADR says so
plainly: it decides whether the sidebar shows the entry, and nothing else. A
custom page is a vue-router route with no server-side gate, so `/rates` stays
reachable by typing its URL, and what actually protects a page is the gate on
the data it fetches — for the Rates page that is `custom:reference.read`, which
every role that can see anything holds. Treat `page:` as navigation, not
authorization.

`*` exists for exactly one row — `security_admin`, seeded by
migration 19 — because a fresh deployment has one account, and an enumerated
grant would be missing every key added after it was written, locking the first
administrator out of the doors nobody else can open. That is the state betbolt's
console boots into: its bootstrap user holds `superadmin`, a role with no
`admin_roles` row and therefore zero permissions. The role editor expands `*`
into an explicit list the first time a human saves it, and `validateGrants`
refuses `*` on write, so the wildcard is a starting point and not a standing
exemption.

**Five enforcement seams, all reading one resolved set.** `adminUserAuthorize`
reads the role row once per authorized request and attaches
`adminUser.permissions: string[]`. From there:

1. `withPermissionGates` binds every resource action to `<id>:<action>` centrally
   in `index.ts`. A resource that declares an action `false` keeps it off; every
   other action, including ones a resource says nothing about, becomes a key
   somebody must hold. Installed in one place so a resource cannot be registered
   ungated.
2. `requireAction(key, handler)` on all 21 console API routes.
3. `withMenuVisibility` hides a sidebar entry whose key the session lacks, and
   resolves a heading to whether anything under it survived.
4. `sensitiveColumn` gates twelve declared columns with both `showIn` (so the
   column is not rendered) and `backendOnly` (so the value is never sent), and
   a query guard so neither can be filtered or sorted on.
5. `custom/can.ts` reads the same array in the Vue bundle, which cannot import
   the module above it. `permissions.test.ts` asserts the two answer identically
   on every arm, including the wildcard and a malformed session.

**The audit trail is gated too, and this was the hole an adversarial review
found.** `audit_events.before_state`, `after_state` and `metadata` carry
verbatim whatever the hook that wrote the row put in them — a withdrawal's
destination address, a role's whole grant list — and `redactSecrets` masks only
top-level keys whose NAME looks secret-ish. Withholding
`field:withdrawals.destination_address` from a role and then letting it open
Audit Events withheld nothing. All three payload columns are now
`field:audit_events.*` keys, which leaves the split an auditor actually wants:
who did what to which object and when stays readable to anybody holding
`audit_events:show`; the payload needs a key of its own.

**A filter is an answer even when the value is withheld.**
`filter__destination_address__eq=T…` returns the row or does not, which is a
yes/no oracle over a column the role was never given, and sorting by a hidden
column ranks every row by it. AdminForth checks filtered columns against
`backendOnly` on `/aggregate` and *not* on the list path
(`restApi.js:1591` vs `:1145`), so `withPermissionGates` also installs a
`beforeDatasourceRequest` guard on every resource that declares a sensitive
column, appended to whatever hooks that resource declared for itself.

**Field permissions grant, they do not hide.** Holding
`field:wallets.address` means you see the column. Betbolt inverts this — there,
holding the permission hides the field — which reads backwards in a matrix where
every other tick grants something. Only the nine declared columns are gated;
deny-by-default over every column would make a column added next week invisible
until somebody noticed, and data that silently disappears is worse than data
that was never hidden.

**No cache.** AdminForth already reloads the account row from the database on
every authorized request, so resolution adds a second small read to a request
that was already making one, and a permission edit applies on the holder's next
click. Betbolt caches the resolved set for 30 seconds and does not invalidate it
when a role is edited through its own CRUD pages or when an account's role
changes, so a revoked grant keeps working for an unpredictable interval, and
per-process caches diverge across replicas. For a handful of console operators
that trade is not worth making.

**Somebody must always be able to grant permissions — and the application cannot
be what enforces it.** `lockout.ts` answers one question — after this change,
how many accounts still hold `admin_roles:edit` AND `admin_roles:show`, the pair
it takes to actually open the editor and save it? — and four doors ask it, so an
operator meets a sentence they can act on. That is the message, not the fence.
AdminForth's built-in "Delete checked" runs every selected record's `beforeSave`
hook CONCURRENTLY (`Promise.all(selectedIds.map(...))` in
`configValidator.js`), and each hook counts the administrators that existed
*before* any of the deletes: select both administrators, click once, and both
hooks see the other's account standing. No application-level count can close
that.

So migration 19 also adds `enforce_console_role_administration`, a
statement-level trigger on `admin_users` (DELETE, UPDATE OF role) and
`admin_roles` (DELETE, UPDATE OF permissions) that counts under one advisory
lock — the same shape as `enforce_webhook_endpoint_quota` in version 8, and for
the same reason. The lock serializes concurrent attempts so the second counts
what the first actually left behind;
`TestConsoleRoleAdministrationSurvivesConcurrentDeletes` proves it with two real
transactions and asserts the second is *waiting on a lock* rather than losing a
race. The trigger exempts an empty `admin_users` table, because a fresh database
seeds its roles before it mints its first account and the console re-mints one
whenever the table is empty. `admin_roles:edit` and `admin_roles:show` are the
only permission keys this schema knows; `permissions.test.ts` reads the
migration and asserts they match `ROLE_ADMINISTRATION_KEYS`.

Betbolt has no check of this kind anywhere. Deleting a role that accounts still
hold is refused by the foreign key (SQLSTATE **23001**, restrict_violation — not
23503), and by a count in the delete hook first so the operator reads a sentence
rather than a constraint name.

**An account may not hand out, or seize, more than it holds.** `admin_users:edit`
used to be harmless alone: only `security_admin` held it, and that role already
held everything. Composable roles changed that, and the obvious "helpdesk, can
reset a password" role was silently a full-takeover role — move any account to
`security_admin`, set its password in the same save (`password` is writable on
edit; it is only hidden from show, list and filter), log in as it.
`refuseIfAmplifying` now guards all three identity doors, on BOTH sides of an
edit: raising an account into a stronger role is one attack and editing an
account that already outranks you is the same attack backwards.

**Per-user overrides are not implemented.** Betbolt's tri-state
`custom_permissions` map is its distinctive feature and was deliberately left
out: with a handful of console accounts, "who can queue a withdrawal" should be
answerable by reading roles rather than every account row. `roleAdministratorsAfter`
and the resolution path already take the grants as an argument, so adding an
override map later is a column and a cell, not a rewrite.

### Seeded roles

Migration 19 seeds `security_admin` = `["*"]` alone, because the foreign key
cannot be added while the live account names a role with no row. `observer` and
`operator` are created by the console at first boot from `seedRoles.ts`, only if
absent — nothing reconciles an existing role back to the code that first
proposed it, so grants tuned from the console survive a redeploy.

`observer` holds every resource read except the two identity tables, plus
`custom:reference.read` and `page:/rates`: 44 keys. `operator` adds every
non-identity write the console offers, all twelve sensitive fields, and four of
the five high-risk doors: 61 keys. The catalog is 74 keys. `confirmation_policy.configure` is the door the
operator does not get, because how many confirmations a deposit needs decides
when customer money counts as final and lowering it releases funds a reorg can
still take back — the one clause of the old matrix carried across unchanged.

The single deliberate behaviour change from the old matrix: `observer` holds
none of the sensitive fields. An auditor can follow every transaction through
the system, and read who changed what in the audit trail, without reading the
counterparty addresses or the recorded payloads.

One correction worth recording, because the mistake is easy to repeat. Loading
the console as an observer shows a Wallets list of nothing but timestamps —
`address` is its only identifying column — so the seed briefly granted
`field:wallets.address` back, on the reasoning that it is the deployment's own
treasury address. `public.wallets` is not the treasury table: it is the HD
derivation table, and `deposit_wallets.wallet_id` is a unique foreign key into
it, so every active deposit wallet has a `wallets` row carrying the customer's
address. That grant was a strict superset of the `field:deposit_wallets.address`
the same seed withholds. A thin Wallets list is the honest rendering of a role
that may not read addresses; if it needs to be useful to an auditor the answer
is another column on it, not that key.

Both seed lists are pinned in `permissions.test.ts` against literals written out
by hand, so a resource added without a decision about who may read it fails a
test rather than widening a role silently.

## Consequences

- A new role needs no deployment. A new *permission* still does, which is
  correct: a key nothing checks grants nothing.
- Version 19 seeds a PLACEHOLDER row for every role a live account already
  names, not just `security_admin`: the foreign key cannot be added while an
  account names a role with no row, and a deployment with a read-only operator
  is exactly that. Those rows grant nothing until the console's next boot fills
  any seeded role whose permissions are still empty. The one thing that gets
  wrong is a human who deliberately empties `observer` rather than deleting it.
- The console's database write surface grows by one table, which
  `database_role_boundary_test.go` pins as a reviewed list.
  `fiatless_runtime` is granted nothing on `admin_roles`; the up migration
  proves that before it commits.
- A fresh database admits only `security_admin` until the console boots. This is
  visible in `TestAdminUserRolesReferenceARow`, which asserts that `observer`
  and `operator` are refused by the foreign key before first boot.
- Rolling back migration 19 discards every permission edit made from the
  console. That is correct rather than regrettable — the code being restored
  reads its matrix from `roles.ts` and would ignore the rows — but a role the old
  schema cannot express is refused up front rather than failing mid-rollback.
- `Rates.vue` is a custom page, not an injection, so AdminForth passes it no
  `adminUser`. It reads the session from the SPA's own store. A component that
  assumed the prop would have hidden its controls from everybody, silently.
- No 2FA on permission changes. Betbolt requires it on all four of its role
  writes; this console has no second factor at all, so every role change is
  audited (`admin_console.admin_roles.*`, evidence written before the change is
  attempted) and that is the whole of it.
