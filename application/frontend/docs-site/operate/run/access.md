---
title: "Access"
external: [psql, sha256sum, openssl, console_psql]
---

# Access

API keys, console accounts and roles, and what to do when nobody can sign in to the console.

## API keys {#api-keys}

Every API call carries a key: `Authorization: Bearer <key>`. The api stores only the key's SHA-256 digest, in
`API_AUTH_KEYS_JSON`, with the scopes it grants. Make a key, then its digest:

```sh
openssl rand -hex 32
printf %s '<the key>' | sha256sum
```

Give the key to its caller through a secret store. Put the digest in the setting, with no quotes around the array:

```sh
API_AUTH_KEYS_JSON=[{"id":"shop-backend","sha256":"<digest>","scopes":["ledger:read","wallets:write","payouts:write","webhooks:manage"]}]
```

| Scope | Opens |
|---|---|
| `ledger:read` | Every read of the merchant API |
| `wallets:write` | Creating customer addresses |
| `payouts:write` | Creating payouts, and answering for [held payments](../../held-payments.md): releasing them or sending them to an address. Give it only to the backend that decides payouts: a key made only to answer can send payouts too |
| `webhooks:manage` | Webhook endpoints, their secrets and deliveries |
| `admin:chains` | The operator routes: networks, tokens, fee limits, confirmations, payout approval |
| `admin:sweep` | Sweep policies, Auto sweep and Sweep now |
| `admin:metrics` | The metrics, and the detail of each check on `/readyz` |

Give each caller its own key with the fewest scopes. The api reads its keys at start: after a change, recreate it
([Applying a change](../install/configuration.md#apply-a-change)). An unknown scope or a malformed entry stops the start,
and the log names it. To replace a key without a gap, see [Change a secret](../connect/secrets.md#rotate).

### The console's own key {#console-key}

The console calls the API with a key of its own. The one image makes it on the first start. Under the production
composition, make one as above: the key goes in the console's `FIATLESS_API_KEY`, and its digest in
`API_AUTH_KEYS_JSON` with `ledger:read`, `wallets:write`, `webhooks:manage`, `admin:sweep` and `admin:chains`.

This key cannot create payouts: your backend requests them and the console approves them, so **Payouts** shows no
**New payout**. To create payouts from the console too, make such a key with `payouts:write` as well, set both settings
yourself, and recreate the api and the console. Know the cost: whoever takes that one key can switch approval off and
pay any address.

## Console accounts {#console-accounts}

### First sign-in {#first-sign-in}

The console's first start creates one `security_admin` account, `admin@fiatless.local`, and prints its password once, to
the container's log:

```sh
docker logs fiatless
```

Under the production composition, read `docker compose --env-file /path/to/operator.env -f compose.yml logs admin`.

That password signs in once, to set your own: at least 12 characters, with an uppercase letter, a lowercase letter and a
digit. The next sign-in sets up your authenticator app. Unused, the printed password stops working after 24 hours, and
the console's next start prints a new one. An account made under **Users** starts the same way.

To choose the first password yourself, set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD` (at least 16
characters) before the first start. Remove both once you have signed in: on a new database they would make that account
again.

### Roles and permissions {#roles}

Each account has one role. Five are ready:

| Role | May |
|---|---|
| `security_admin` | Do everything, permissions added later included. The only role that manages accounts and roles |
| `operator` | Run the networks, tokens and sweeps, and create payouts. It approves none |
| `merchant` | See payments, payouts and customers, create payouts, manage webhooks |
| `approver` | See payouts and held payments, approve or reject the payouts that wait, and answer the held payments that do. It creates none |
| `observer` | Read, without addresses |

Give each person an account of their own and the smallest role. Under **Roles** you can make another role and tick what
it may do. You can only change a role or an account that holds nothing your own role lacks; the refusal names what you
lack. **Sensitive fields** there hide columns with addresses, but a role that sees a transaction's hash can look its
addresses up on the chain.

A new password ends every session of the account, and its [AI clients'](../connect/ai-clients.md) connections. To sign an
account out without one, press **End sessions** on its page under **Users**. A session lasts 12 hours at most. The Audit
log records every sign-in and every change.

### A code for each change {#a-code-for-each-change}

Some changes ask for a code from your authenticator app: approving a payout, sending a held payment to an address, the
approval mode and limits, price sources, confirmations, fee limits, and changes to accounts, roles and AI clients. For
five minutes after a code the same browser is asked for none; a browser the console sees at a private address, such as
over a VPN, is asked each time. A code works once, so wait for the next one. Rejecting a payout and releasing a held
payment ask for none.

### Too many failed sign-ins {#too-many-failed-sign-ins}

The sign-in form answers `Too many failed sign-ins.` with the time to wait:

- after 5 wrong passwords from one address, that address waits 15 minutes;
- after 10 wrong passwords from anywhere, each further try waits longer, up to 15 minutes.

A browser that completed a sign-in to the account in the last 30 days skips the second limit. So while someone keeps
guessing, sign in from such a browser. Any other can be held for as long as the guessing goes on: let another account
find the guessing addresses in the Audit log (**Held back sign-ins**), and block them at the proxy.

The console takes the address from the header `ADMINFORTH_CLIENT_IP_HEADER` names, so your proxy must overwrite that
header on every request ([TLS and the proxy](../connect/tls-proxy.md#requirements)). Otherwise a guesser can make up
addresses.

## When the console cannot open a door {#database-doors}

When no account that could help can sign in, change the accounts in the database. Each block below writes its audit row
with the change. First define `console_psql`. With the one image:

```sh
console_psql() {
  docker exec -i fiatless /bin/sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/admin-password) exec psql -h /run/fiatless -U fiatless_admin -d fiatless "$@"' sh "$@"
}
```

Under the production composition, put the line `*:*:*:fiatless_admin:<password>` in a passfile of mode `0600`. For a
database whose certificate a private CA signed, name its bundle in `sslrootcert` (`system` needs libpq 16 or later):

```sh
console_psql() { PGPASSFILE=/path/to/pgpass psql "host=<host> dbname=fiatless user=fiatless_admin sslmode=verify-full sslrootcert=system" "$@"; }
```

### Full access lost {#full-access-lost}

Saving `security_admin` in the Roles editor replaces its full access with the ticked list. Put it back:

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

It must print `INSERT 0 1` and `UPDATE 1`.

### The last security admin lost the authenticator {#the-last-security-admin-lost-the-authenticator}

A security admin resets anyone else's: **Reset two-factor** on the account's page under **Users**. If it says that the
sessions were not ended, press it again. Nobody can reset their own. When no other account can reset yours:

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

It must print `INSERT 0 1` and `UPDATE 1`, then how many sessions and AI clients it ended. `INSERT 0 0` means that no
account has this e-mail. Sign in at once, since whoever signs in next with the password sets up the authenticator, and
change the password if anyone else may know it.

### A lost password with nobody to set a new one {#a-lost-password-with-nobody-to-set-a-new-one}

Make the password's hash with the console's own code. Use at least 16 characters, with an uppercase letter, a lowercase
letter and a digit:

```sh
read -rs NEW_PASSWORD && export NEW_PASSWORD
docker exec -i -e NEW_PASSWORD -w /code fiatless /usr/local/bin/node --input-type=module -e \
  'const { default: AdminForth } = await import("adminforth"); console.log(await AdminForth.Utils.generatePasswordHash(process.env.NEW_PASSWORD));'
unset NEW_PASSWORD
```

Under the production composition, run the same `node` command with
`docker compose --env-file /path/to/operator.env -f compose.yml exec -T -e NEW_PASSWORD -w /code admin node ...`.
Then store the line it printed:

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

It prints what the reset above prints. The authenticator stays as it was: if it is lost too, run that reset as well.

## The assistant {#the-assistant}

A read-only assistant in the console answers questions for roles that hold `custom:assistant.use`. How to turn it on and
off, and what it sends to the AI provider, is under [Optional services](../connect/optional-services.md#assistant).

Never pay, approve or change anything because it said so: its answers can repeat instructions hidden in customer ids,
token names and other people's texts. Open the record's own page.

Each person may ask 100 questions a day. An answer takes at most 25 model calls; a longer one offers Continue, which is
another question. A question and the messages sent while it is answered keep at most 100 KiB of text. The Audit log
records each question and each read, without the text. Conversations are deleted after 30 days.
