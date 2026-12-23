---
title: "Access"
external: [psql, sha256sum, openssl, console_psql]
---

# Access

API keys and their scopes, console accounts, roles and two-factor sign-in, and the doors to use when the console
itself cannot open them.

## API keys {#api-keys}

Every API call carries a key: `Authorization: Bearer <key>`. The api keeps no key, only each key's SHA-256 digest in
`API_AUTH_KEYS_JSON`, with the scopes it grants. Mint each key fresh, give it to one caller through that caller's
secret store, and store only its digest:

```sh
openssl rand -hex 32
printf %s '<the key>' | sha256sum
```

Write the array bare: as below in the one image's `--env-file` or the composition's settings file, and alone in the file
its `_FILE` form names.

```sh
API_AUTH_KEYS_JSON=[{"id":"shop-backend","sha256":"<digest>","scopes":["ledger:read","wallets:write","payouts:write","webhooks:manage"]}]
```

`docker run --env-file` and a `_FILE` file keep quotes, so a quoted array stops the api at start. Quote it only on a
shell's command line, which strips them: `-e API_AUTH_KEYS_JSON='[...]'`.

| Scope | Opens |
|---|---|
| `ledger:read` | Every read of the merchant API: networks, assets, addresses, payments, payouts, balances |
| `wallets:write` | Creating customer addresses |
| `payouts:write` | Creating payouts: give it only to the one backend that decides payouts |
| `webhooks:manage` | Webhook endpoints, their secrets and deliveries |
| `admin:chains` | The operator doors: networks, tokens, fee limits, confirmation counts, payout approval, and which [private addresses](../reference/http.md#setwebhookprivateaddresses) webhook endpoints may reach |
| `admin:sweep` | Sweep policies, Auto sweep and Sweep now |
| `admin:metrics` | `/api/v1/admin/metrics`, and the detail of each check on `/readyz` |

There is no wildcard scope. An unknown scope, or a malformed entry, stops the api at start, naming it.

Give each caller its own key: your shop's backend, the console, the metrics scraper. A key is withdrawn by removing
its entry. To rotate one without a gap, add the new key's entry beside the old, recreate the api, move the caller to
the new key, then remove the old entry and recreate the api again. The api reads its keys only at start, so recreate
it after each change (`up -d --force-recreate api` under the production composition, or a new container from the one
image).

### The console's own key {#console-key}

The console calls the API with a key of its own. The one image generates it on its first start and adds its digest
to your keys itself, with `ledger:read`, `wallets:write`, `webhooks:manage`, `admin:sweep` and `admin:chains`; you
set nothing. Under the production composition, mint it as above, put the key in the console's `FIATLESS_API_KEY` and
its digest, with those five scopes, in `API_AUTH_KEYS_JSON`.

That key holds no `payouts:write`, so your backend requests payouts and the console approves them. The console asks
the api what its key holds (`GET /api/v1/key`, which any valid key may call): without `payouts:write`, **Payouts**
shows no **New payout** and says that this console cannot create payouts.

To create payouts from the console too, give it a key of your own that holds `payouts:write` beside those five: mint
it as above, put the key in the console's `FIATLESS_API_KEY` and its digest, with the six scopes, in
`API_AUTH_KEYS_JSON`, then recreate the api and the console. With `FIATLESS_API_KEY` set, the one image adds no key of
its own. Weigh what that costs first: `admin:chains` also changes payout approval, so one console key could then both
switch approval off and request a payout to any address.

## Console accounts {#console-accounts}

### First sign-in {#first-sign-in}

The console's first start, while `admin_users` is empty, creates one `security_admin` account, the same on every
network. With no `ADMINFORTH_BOOTSTRAP_PASSWORD` set, it mints a password and prints it once to the container's log,
with the account's e-mail: `admin@fiatless.local`, or `ADMINFORTH_BOOTSTRAP_EMAIL` when set. Read it there:

```sh
docker logs fiatless
```

Under the production composition, read the console's log instead
(`docker compose --env-file /path/to/operator.env -f compose.yml logs admin`).

The database keeps only its hash. That password signs in once, and only to set your own: at least 12 characters,
with an uppercase letter, a lowercase letter and a digit. It opens no session, and once yours is set it signs in no
more, so a log that is kept or shipped holds nothing that does. Then sign in with your own password: the console sets
up the authenticator app before it opens.

Unused, the printed password stops working 24 hours after it was printed. A start of the console after that, while
that account is still the only one, makes it again and prints a new password the same way. A restart inside the 24
hours prints nothing. If the log is gone before you read it, restart the console once the 24 hours are over, or set a
new password as in [A lost password with nobody to set a new one](#a-lost-password-with-nobody-to-set-a-new-one);
that one too only sets your own at its first sign-in.

An account an administrator makes under Users works the same way: its first sign-in, with the password the
administrator chose, only sets its own, and the next sets up its authenticator app.

To choose the first password yourself, set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD` before
the first start: at least 16 characters, not one short pattern repeated. Nothing is printed then, and that password too
only sets your own.

**Remove both settings once you have signed in.** The console reads them whenever it starts on a database with no
account: on a new database, such as a dump restored into a new install, it makes the account again from them, with a
password change required at its first sign-in. Your old authenticator does not carry over: the account sets up a new
one. A password left in the settings would open that account to whoever reads them.

### Roles and permissions {#roles}

Each account has one role. Five come seeded: `security_admin` (every permission, `*`, including those added later),
`operator` (treasury and network operations), `observer` (read only), `merchant` (payments, payouts and customers) and
`approver` (sees payouts, and approves or rejects the ones that wait). An install that already has a role named
`approver` keeps it as it is. Under Roles you can make others, ticking what each may do. The doors that move money or
change the install each need their own permission, such as `custom:blockchains.configure` (networks and tokens),
`custom:withdrawals.approve` (approving payouts), `custom:payout_limits.configure` (the payout limits),
`custom:treasury.rebind` (starting a network over) and `custom:sessions.manage` (signing accounts out). Roles shows what
each role holds. A seeded role you delete (only one no account holds can be) comes back at the next console start with
its seed permissions; to retire one, empty it. Every change of a role, an account or a door is in the Audit log with the
person and the reason. So is each completed sign-in, password and code, as **Signed in** with its address and browser,
and the account the console makes at its first start, as **Created the first account**. The log names a person by e-mail
and, in the row's details, by the account's id, which a new e-mail does not change. The console keeps every e-mail in
lower case, so a sign-in ignores case.

A list of linked records to choose from, a filter's or a form's, shows them only to a role that may list them.
Networks, coins and chain families also show to a role that holds `custom:reference.read`. So a role that invites or
edits accounts needs `admin_roles:list` to choose a role, and a choice of payouts lists payouts only, never sweeps or
gas top-ups. A linked record's label, such as the asker's email on an assistant session or the customer id on a
deposit gap, shows to any role that may read the row that links to it.

Under Roles, **Sensitive fields** are the columns a role sees only with their own key: the addresses of customers,
wallets, payments, payouts and transactions, a payout's destination tag, and what an audit row recorded. The seeded
`operator` holds them all, `merchant` those of customers, payments and payouts, `approver` a payout's address and tag,
and `observer` none. Such a key hides a column and nothing more: a transaction's hash shows to every role that may read
its row, and on a public chain the hash, like the amount and time beside it, leads to the transaction's addresses. A
role that must not learn addresses gets no read that shows a transaction: none of payments, payouts, transactions or
cases, and not **Balances**.

Whatever the role, one read of a list returns at most 1000 rows, and its filters take at most 1000 values and 16384
characters in all. The console's own pages stay well below that; a larger read, from a script or the assistant, is
refused with the bound named, so read page by page.

### Who may change whom {#who-may-change-whom}

A role, an account, its sessions and its second factor carry rank. You can change one only if it holds nothing your
own role does not. So you cannot edit, delete or reset an account that outranks you, or sign it out. You also cannot
edit or delete a role stronger than yours. The refusal names what you lack:

```
Editing role "security_admin" needs permissions your own role does not hold: *.
Managing this account's sessions needs permissions your own role does not hold: *.
```

A role that does not exist is refused too. Ask an account that holds what the refusal names.

### A code for each change {#a-code-for-each-change}

Some changes ask for a code from your authenticator app even when you are signed in: approving a payout (the code's
dialog names the amount, the asset and the address it sends to), the payout approval mode and limits, a coin's price
sources and a price source's switch, a network's confirmations and fee limits, and changes to accounts, roles,
two-factor sign-in and AI clients' access. Rejecting a payout asks none: it sends nothing. A code works once. After one,
the same browser asks for none for five minutes ([From a private address](#a-code-for-each-change-private-address)).
An AI client cannot give a code, so it cannot make these changes.

### Signing an account out {#signing-an-account-out}

A new password set under Users ends every session the account had, and every connection of its
[AI clients](../connect/ai-clients.md). If you changed your own, your other sessions end and this one stays open. If the
save answers `The password of <email> was changed, but its open sessions were not ended. Save the new password
again.`, save it again.

Any other time, open the account under Users. It shows how many sessions it has open, and **End sessions** signs it out
everywhere, its AI clients too. This needs `custom:sessions.manage`, and an account that does not outrank you.
Each revoke is audited. A session lasts at most 12 hours, whatever the sign-in form's "remember me" says.

### Too many failed sign-ins {#too-many-failed-sign-ins}

The sign-in form answers `Too many failed sign-ins. Try again in 15 min.` (or a shorter wait) when one of two limits
holds a password try back:

- **One address at one account.** After 5 wrong passwords from one address, that address waits 15 minutes before it
  may try that account again. A correct password clears its count.
- **One account from anywhere.** After 10 wrong passwords from any addresses, each try waits 1 second, then 2, 4 and
  so on, up to 15 minutes, and every further wrong password starts the wait again. A day with no wrong password clears
  the count.

A browser that completed a sign-in to the account, password and code, in the last 30 days skips the second limit,
from any address ([A browser that signed in before](#a-browser-that-signed-in-before)).

To get in while someone keeps guessing, sign in from a browser that signed in to the account before, or have another
account sign in and look up the guessing addresses in the Audit log (**Held back sign-ins**), then block them at the
TLS terminator or firewall. The wait ends within 15 minutes of the last counted guess
([Who a guesser holds back](#who-a-guesser-holds-back), [Held back sign-ins](#held-back-sign-ins),
[Where the counts live](#where-the-counts-live)).

The address comes from `ADMINFORTH_CLIENT_IP_HEADER`, which the console believes only from a trusted proxy: loopback
and the networks of the console's own interfaces, or exactly the addresses `CONSOLE_TRUSTED_PROXIES` lists. Reach the
console only through a TLS terminator that overwrites the header you set there on every request
([Where the address comes from](#where-the-address-comes-from)).

The same terminator must set `X-Forwarded-Proto` to `https` on every request (nginx:
`proxy_set_header X-Forwarded-Proto $scheme;`). The console reads TLS from that header alone: without it, it marks no
cookie `Secure` and sends no `Strict-Transport-Security`.

## When the console cannot open a door {#database-doors}

The doors below change console accounts and roles in the database, for when no account that may do so can sign in.
Each SQL block writes its audit row in the same transaction as the change. Run each as the console's own database
role, `fiatless_admin`. Define a `console_psql` for your layout first. With the one image, whose container is named
`fiatless`:

```sh
console_psql() {
  docker exec -i fiatless /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/admin-password) exec psql -h /run/fiatless -U fiatless_admin -d fiatless "$@"' sh "$@"
}
```

Under the production composition, as `fiatless_admin`, with its password in a passfile only you may read (mode `0600`,
one line `*:*:*:fiatless_admin:<password>`), never in a URL on the command line, which every account on the host reads.
`sslrootcert=system` trusts the host's CAs, for a database whose certificate a public CA signed (libpq 16 or later);
for a private CA, name its bundle instead, `sslrootcert=<CA bundle>`:

```sh
console_psql() { PGPASSFILE=/path/to/pgpass psql "host=<host> dbname=fiatless user=fiatless_admin sslmode=verify-full sslrootcert=system" "$@"; }
```

### Full access lost {#full-access-lost}

`security_admin` is the one role holding `*`. That means every permission, including those added to the console
later. The console never saves `*`: saving `security_admin` in the Roles editor replaces it with the ticked list,
which leaves out later permissions. Put `*` back like this:

```sh
console_psql -v ON_ERROR_STOP=1 -v operator='your name' <<'SQL'
-- restore full access
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id,
                                 before_state, after_state, metadata, occurred_at)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_roles.edit', 'admin_role', name,
       jsonb_build_object('permissions', permissions), '{"permissions": ["*"]}',
       '{"via": "database", "runbook": "console-access#full-access-lost"}', now()
  FROM public.admin_roles WHERE name = 'security_admin';
UPDATE public.admin_roles SET permissions = '["*"]'::jsonb WHERE name = 'security_admin';
COMMIT;
SQL
```

It must print `INSERT 0 1` and `UPDATE 1`. Each holder's next request has full access again.

### The last security admin lost the authenticator {#the-last-security-admin-lost-the-authenticator}

Any other account is reset from the console: a security admin opens it under Users and clicks **Reset two-factor**.
The reset is audited and signs the account out, its AI clients' connections too, and the account sets up a new
authenticator at its next sign-in ([A reset that ended no sessions](#a-reset-that-ended-no-sessions)). Nobody can
reset their own. When no other account can reset yours, do it here:

```sh
console_psql -v ON_ERROR_STOP=1 -v email='owner@example.com' -v operator='your name' <<'SQL'
-- reset a second factor
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_users.twofa_reset',
       'admin_user', id, '{"via": "database", "runbook": "console-access#the-last-security-admin-lost-the-authenticator"}', now()
  FROM public.admin_users WHERE email = lower(:'email');
UPDATE public.admin_users SET twofa_secret = NULL WHERE email = lower(:'email');
UPDATE public.admin_console_sessions SET revoked_at = now()
 WHERE starts_with(key, 'session:' || (SELECT id FROM public.admin_users WHERE email = lower(:'email')) || ':')
   AND revoked_at IS NULL;
DELETE FROM public.mcp_connections WHERE user_id = (SELECT id FROM public.admin_users WHERE email = lower(:'email'));
COMMIT;
SQL
```

It must print `INSERT 0 1`, then `UPDATE 1`, then `UPDATE` and `DELETE` with the number of sessions and AI client
connections it ended (0 is fine).
`INSERT 0 0` means the email did not match. Whoever signs in next with that password sets up the authenticator, and
once one is set up no other sign-in can replace it. So sign in straight away, and change the password once you are in
if anyone else might know it: a new password also ends every sign-in still waiting at its second step.

### A lost password with nobody to set a new one {#a-lost-password-with-nobody-to-set-a-new-one}

An administrator sets a new password under Users. When no account that may do so can sign in, make the hash with the
console's own code in the image, then store it. The password stays out of the command line, the shell history and the
log. With the one image:

```sh
read -rs NEW_PASSWORD && export NEW_PASSWORD
docker exec -i -e NEW_PASSWORD -w /code fiatless /usr/local/bin/node --input-type=module -e \
  'const { default: AdminForth } = await import("adminforth"); console.log(await AdminForth.Utils.generatePasswordHash(process.env.NEW_PASSWORD));'
unset NEW_PASSWORD
```

Under the production composition, run the same `node` command in the console's container:
`docker compose --env-file /path/to/operator.env -f compose.yml exec -T -e NEW_PASSWORD -w /code admin node ...`.
Use at least 16 characters, with an uppercase letter, a lowercase letter and a digit. The command prints one line: a
salt and a hash in hex, joined by a colon. Pass that line in:

```sh
console_psql -v ON_ERROR_STOP=1 -v email='owner@example.com' -v hash='<the printed hash>' -v operator='your name' <<'SQL'
-- set a password
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_users.edit', 'admin_user', id,
       '{"via": "database", "changed_fields": ["password"], "runbook": "console-access#a-lost-password-with-nobody-to-set-a-new-one"}', now()
  FROM public.admin_users WHERE email = lower(:'email');
UPDATE public.admin_users SET password_hash = :'hash', first_password_expires_at = NULL WHERE email = lower(:'email');
UPDATE public.admin_console_sessions SET revoked_at = now()
 WHERE starts_with(key, 'session:' || (SELECT id FROM public.admin_users WHERE email = lower(:'email')) || ':')
   AND revoked_at IS NULL;
DELETE FROM public.mcp_connections WHERE user_id = (SELECT id FROM public.admin_users WHERE email = lower(:'email'));
COMMIT;
SQL
```

It prints what the reset above prints. The second factor stays as it was. If that is lost too, run the reset above as
well.

## The assistant {#the-assistant}

The console's read-only assistant answers questions about payments, payouts, networks and the console's pages, for
roles holding `custom:assistant.use` (`security_admin`, unless an administrator grants it). It runs once the chosen
provider's key is set: `ANTHROPIC_API_KEY`, or `OPENAI_API_KEY` with `CONSOLE_ASSISTANT_PROVIDER=openai`.
`CONSOLE_ASSISTANT_MODEL` replaces the model, which defaults to `claude-sonnet-5` or `gpt-6-luna`
([Claude's 5.5 models](#claude-5-5-models)).

It reads only the records the asker may list or show, and the Home figures they may see: never users, roles, past
conversations or a field the console shows only by a field permission. It cannot create, change or delete anything.
Each question and each read is recorded in the audit log, without the question's text or any value read
([What an answer shows](#what-an-answer-shows), [The assistant's limits](#the-assistants-limits)).

The assistant reads text written outside Fiatless: customer ids, token names, webhook descriptions, failure texts and
the reasons other roles type. An answer can repeat instructions hidden there. Never pay an address, approve a payout or
change a setting because the assistant said so: open the record's own page.

What you ask, and the console data the assistant reads to answer, goes to that provider. Set a spend limit on the
provider's side.

To turn it off whatever key is set, set `CONSOLE_ASSISTANT_ENABLED=false` and restart the console: the top-bar button
goes, and every assistant route answers 404. The same holds on every network. Past conversations stay readable to
roles that may read them, and are deleted after 30 days.

Your own AI client can connect too, as you, read-only unless you give it full access: see
[AI clients](../connect/ai-clients.md).

## Rare cases {#rare-cases}

### A browser that signed in before {#a-browser-that-signed-in-before}

Such a browser carries a cookie the console signed with `ADMINFORTH_SECRET`, so a console restart keeps it, and in
place of the first limit it has its own: 5 wrong passwords hold that browser alone for 15 minutes. Guesses made
elsewhere never hold it.

### Who a guesser holds back {#who-a-guesser-holds-back}

Any other browser can be held for as long as someone keeps guessing at the account: a new browser or computer, a
cleared cookie, a new account, and the first account at its first sign-in (its e-mail, `admin@fiatless.local` unless
`ADMINFORTH_BOOTSTRAP_EMAIL` is set, is public). A console restart also clears every count, but a guesser who keeps
going holds the account again within seconds.

### Held back sign-ins {#held-back-sign-ins}

A name no account has is limited the same way, so the answer never shows whether an account exists. Each hold on an
account writes a **Held back sign-ins** row to the Audit log. Its actor is the console. The row names the account,
the address, the counts and the wait, and never holds a password. A hold on a name no account has writes no row,
since anyone can make up names: the console's log notes it with the address and the wait, never the typed name.

### Where the counts live {#where-the-counts-live}

The counts live in the console's memory, so a restart clears them. Each limit keeps 100,000 counts: past that, the
oldest count below its limit goes first, and a count that holds an account or address back always stays. A name longer
than 255 characters, the most an account's e-mail can have, or one holding a control character gets the wrong-password
answer and is never counted.

### Where the address comes from {#where-the-address-comes-from}

Loopback and the console's own networks are where a proxy beside it and Docker's port mapping connect from. A
connection from an address that is no trusted proxy is that address, whatever headers it sends. Without
`ADMINFORTH_CLIENT_IP_HEADER`, a connection from a trusted proxy takes the address from headers any client can send:
the last `X-Forwarded-For` entry, then `X-Real-IP`, `X-Client-IP`, `Forwarded`, `Client-IP`, `X-Host` and similar. So
unless a terminator in front overwrites those headers, a client picks its own address: it can spread guesses over
made-up addresses, or spend another address's tries and hold that address back. A value that is not exactly one
address, such as a list, or that is private reads as the connection's own address. A private address, such as
Docker's bridge, or one longer than 64 characters reads as no address, and all such clients share one count, except
browsers that signed in.

### From a private address {#a-code-for-each-change-private-address}

The five minutes are kept for the address the console sees. A browser on a private address, such as a VPN or an
office network with no proxy that forwards the address, gets no five minutes: each change takes its own code, and a
code works once, so wait for the next one.

### A reset that ended no sessions {#a-reset-that-ended-no-sessions}

If **Reset two-factor** answers that the account's open sessions were not ended, click it again: a factor is cleared
only once its sessions are ended.

### Claude's 5.5 models {#claude-5-5-models}

Claude's 5.5 models are not supported yet: on an account created since 2026-08-31 they can refuse a turn once the
tools change mid-conversation, and the assistant adds each tool it loads.

### What an answer shows {#what-an-answer-shows}

The assistant cannot open a page or draw a chart: a chart in an answer shows as its code, and the assistant is told to
give figures as tables. HTML and formulas in an answer show as text. An answer shows no image, links only to console
pages and loads nothing by itself.

### The assistant's limits {#the-assistants-limits}

Each person may ask 100 questions a day, and a message sent while an answer is still being written counts as one. A
question and those messages keep at most 100 KiB of text in its conversation; a message past that still reaches the
assistant but is not kept. An answer takes at most 25 model calls; a longer one pauses and offers Continue, which is
another question.
