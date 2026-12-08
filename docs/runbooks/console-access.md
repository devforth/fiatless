# Console access runbook

The doors for console accounts and roles, including the ones to use when the
console itself cannot open them. Run each SQL block with the console's own
login: the `DATABASE_URL` from the admin environment file (`fiatless_admin`).
Each block writes its audit row in the same transaction as the change.

## Who may change whom

A role, an account, its sessions and its second factor carry rank. You can
change one only if it holds nothing your own role does not. So you cannot edit,
delete or reset an account that outranks you, or sign it out. You also cannot
edit or delete a role stronger than yours. The refusal names what you lack:

```
Editing role "security_admin" needs permissions your own role does not hold: *.
Managing this account's sessions needs permissions your own role does not hold: *.
```

A role that does not exist is refused too. Ask an account that holds what the
refusal names.

## Full access lost

`security_admin` is the one role holding `*`. That means every permission,
including those added to the console later. The console never saves `*`:
saving `security_admin` in the Roles editor replaces it with the ticked list,
which leaves out later permissions. Put `*` back like this:

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -v operator='your name' <<'SQL'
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

It must print `INSERT 0 1` and `UPDATE 1`. Each holder's next request has full
access again.

## The last security admin lost the authenticator

Any other account is reset from the console: a security admin opens it under
Users and clicks **Reset two-factor**. The reset is audited and signs the
account out, and the account sets up a new authenticator at its next sign-in.
If it answers that the account's open sessions were not ended, click it again:
a factor is cleared only once its sessions are ended. Nobody can reset their
own. When no other account can reset yours, do it here:

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -v email='owner@example.com' -v operator='your name' <<'SQL'
-- reset a second factor
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_users.twofa_reset',
       'admin_user', id, '{"via": "database", "runbook": "console-access#the-last-security-admin-lost-the-authenticator"}', now()
  FROM public.admin_users WHERE email = :'email';
UPDATE public.admin_users SET twofa_secret = NULL WHERE email = :'email';
UPDATE public.admin_console_sessions SET revoked_at = now()
 WHERE starts_with(key, 'session:' || (SELECT id FROM public.admin_users WHERE email = :'email') || ':')
   AND revoked_at IS NULL;
COMMIT;
SQL
```

It must print `INSERT 0 1`, then `UPDATE 1`, then `UPDATE` with the number of
sessions it ended (0 is fine). `INSERT 0 0` means the email did not match.
Whoever signs in next with that password sets up the authenticator, and once
one is set up no other sign-in can replace it. So sign in straight away, and
change the password once you are in if anyone else might know it: a new
password also ends every sign-in still waiting at its second step.

## A lost password with nobody to set a new one

An administrator sets a new password under Users. When no account that may do
so can sign in, make the hash with the console's own image, then store it. The
password stays out of the command line, the shell history and the log:

```sh
read -rs NEW_PASSWORD && export NEW_PASSWORD
docker compose --env-file /path/to/operator.env -f compose.yml exec -T -e NEW_PASSWORD admin node --input-type=module -e \
  'const { default: AdminForth } = await import("adminforth"); console.log(await AdminForth.Utils.generatePasswordHash(process.env.NEW_PASSWORD));'
unset NEW_PASSWORD
```

On the local stack, use `docker compose -f application/deploy/local/compose.yml`
instead. Use at least 16 characters, with an uppercase letter, a lowercase
letter and a digit. The command prints one line: a salt and a hash in hex,
joined by a colon. Pass that line in:

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -v email='owner@example.com' -v hash='<the printed hash>' -v operator='your name' <<'SQL'
-- set a password
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_users.edit', 'admin_user', id,
       '{"via": "database", "changed_fields": ["password"], "runbook": "console-access#a-lost-password-with-nobody-to-set-a-new-one"}', now()
  FROM public.admin_users WHERE email = :'email';
UPDATE public.admin_users SET password_hash = :'hash', first_password_expires_at = NULL WHERE email = :'email';
UPDATE public.admin_console_sessions SET revoked_at = now()
 WHERE starts_with(key, 'session:' || (SELECT id FROM public.admin_users WHERE email = :'email') || ':')
   AND revoked_at IS NULL;
COMMIT;
SQL
```

It prints what the reset above prints. The second factor stays as it was. If
that is lost too, run the reset above as well.

## Too many failed sign-ins

The sign-in form answers `Too many failed sign-ins. Try again in 15 min.` (or
a shorter wait) when one of two limits holds a password try back:

- **One address at one account.** After 5 wrong passwords from one address,
  that address waits 15 minutes before it may try that account again. A
  correct password clears its count.
- **One account from anywhere.** After 10 wrong passwords from any
  addresses, each try waits 1 second, then 2, 4 and so on, up to 15 minutes,
  and every further wrong password starts the wait again. A day with no wrong
  password clears the count.

A browser that completed a sign-in to the account, password and code, in the
last 30 days skips the second limit, from any address. It carries a cookie
the console signed with `ADMINFORTH_SECRET`, so a console restart keeps it,
and in place of the first limit it has its own: 5 wrong passwords hold that
browser alone for 15 minutes. Guesses made elsewhere never hold it.

Any other browser can be held for as long as someone keeps guessing at the
account: a new browser or computer, a cleared cookie, a new account, and the
bootstrap account at its first sign-in (its email, `admin@fiatless.local`
unless `ADMINFORTH_BOOTSTRAP_EMAIL` is set, is public). To get in while that
lasts, sign in from a browser that signed in to the account before, or have
another account sign in and look up the guessing addresses in the audit log
(**Held back sign-ins**), then block them at the TLS terminator or firewall.
The wait ends within 15 minutes of the last counted guess. A console restart
also clears every count, but a guesser who keeps going holds the account again
within seconds.

A name no account has is limited the same way, so the answer never shows
whether an account exists. Each hold on an account writes a **Held back
sign-ins** row to the audit log. Its actor is the console. The row names the
account, the address, the counts and the wait, and never holds a password. A
hold on a name no account has writes no row, since anyone can make up names:
the console's log notes it with the address and the wait, never the typed
name.

The counts live in the console's memory, so a restart clears them.

The address comes from `ADMINFORTH_CLIENT_IP_HEADER` (see
[production.env.reference](../../application/deploy/production/production.env.reference)).
Without it, AdminForth takes it from headers any client can send: the last
`X-Forwarded-For` entry, then `X-Real-IP`, `X-Client-IP`, `Forwarded`,
`Client-IP`, `X-Host` and similar. It falls back to the connection's own
address only when none is set or the one set is private. So unless a
terminator in front overwrites those headers, a client picks its own address:
it can spread guesses over made-up addresses, or spend another address's tries
and hold that address back.
Reach the console only through a TLS terminator that overwrites the header
you set there on every request. A private address, such as Docker's bridge
on the local stack, reads as no address, and all such clients share one
count, except browsers that signed in.

The same terminator must set `X-Forwarded-Proto` to `https` on every request
(nginx: `proxy_set_header X-Forwarded-Proto $scheme;`). The console reads
TLS from that header alone: without it, it marks no cookie `Secure` and
sends no `Strict-Transport-Security`.

## Signing an account out

A new password set under Users ends every session the account had. If you
changed your own, your other sessions end and this one stays open. If the save
answers `The password of <email> was changed, but its open sessions were not
ended. Save the new password again.`, save it again.

Any other time, open the account under Users. Its **Active sessions** panel
lists where it is signed in, and **Revoke all sessions** signs it out
everywhere. This needs `custom:sessions.manage`, and an account that does not
outrank you. Each revoke is audited. A session lasts at most 12 hours, whatever
the sign-in form's "remember me" says.

## First sign-in

The console's first start, while `admin_users` is empty, creates one
`security_admin` account, the same on every network. With no
`ADMINFORTH_BOOTSTRAP_PASSWORD` set, it mints a password and prints it once to
the console container's log, with the account's e-mail: `admin@fiatless.local`,
or `ADMINFORTH_BOOTSTRAP_EMAIL` when set. Read it there:

```sh
docker compose -f application/deploy/local/compose.yml logs admin
```

The database keeps only its hash. That password signs in once, and only to set
your own: at least 12 characters, with an uppercase letter, a lowercase letter
and a digit. It opens no session, and once yours is set it signs in no more, so
a log that is kept or shipped holds nothing that does. Then sign in with your
own password: the console sets up the authenticator app before it opens.

Unused, the printed password stops working 24 hours after it was printed. A
start of the console after that, while that account is still the only one,
makes it again and prints a new password the same way. A restart inside the
24 hours prints nothing. If the log is gone before you read it, restart the
console once the 24 hours are over, or set a new password as in
[A lost password with nobody to set a new one](#a-lost-password-with-nobody-to-set-a-new-one);
that one too only sets your own at its first sign-in.

An account an administrator makes under Users works the same way: its first
sign-in, with the password the administrator chose, only sets its own, and the
next sets up its authenticator app.

To choose the first password yourself, set `ADMINFORTH_BOOTSTRAP_EMAIL` and
`ADMINFORTH_BOOTSTRAP_PASSWORD` before the first start: at least 16
characters, with no weak pattern. Nothing is printed then, and that password
too only sets your own. Remove both once you have signed in.

## The assistant

The console's read-only assistant answers questions about payments, payouts,
networks and the console's pages, for roles holding `custom:assistant.use`
(security_admin, unless an administrator grants it). It runs once the chosen
provider's key is set: `ANTHROPIC_API_KEY`, or `OPENAI_API_KEY` with
`CONSOLE_ASSISTANT_PROVIDER=openai`. `CONSOLE_ASSISTANT_MODEL` replaces the
model, which defaults to `claude-sonnet-5` or `gpt-6-luna`. Claude's 5.5 models
are not supported yet: on an account created since 2026-08-31 they can refuse a
turn once the tools change mid-conversation, and the assistant adds each tool it
loads.

To turn it off whatever key is set, set `CONSOLE_ASSISTANT_ENABLED=false` and
restart the console: the top-bar button goes, and every assistant route answers
404. The same holds on every network. Past conversations stay readable to roles
that may read them, and are deleted after 30 days.
