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

## Deployment tips

You have Dockerfile ready for production deployment. You can test the build with:

```bash
docker build -t admin-app-image .
docker run -p 3500:3500 \
  -e ADMINFORTH_SECRET="$(openssl rand -hex 32)" \
  -e ADMINFORTH_BOOTSTRAP_EMAIL="owner@example.com" \
  -e ADMINFORTH_BOOTSTRAP_PASSWORD="$(openssl rand -base64 24)" \
  -v $(pwd)/db:/code/db admin-app-image
```

The bootstrap email and password are required only while `admin_users` is
empty. Store all three values in your secret manager; never commit them to an
environment file or reuse the generated bootstrap password.

To set non-sensitive environment variables in production, use `.env.prod` file.
For sensitive variables, use direct docker environment variables or secrets from your vault.

## Two-factor sign-in

Every account signs in with its password and a code from an authenticator app.
There is no skip. An account with no authenticator, the bootstrap account
included, sets one up at its next sign-in.

Lost authenticator: a security admin opens the account under Users and clicks
**Reset two-factor**. The reset is audited and signs the account out, and it
sets up a new authenticator at its next sign-in. Nobody can reset their own.

The last security admin lost theirs: reset it in the database with the
console's own login, the `DATABASE_URL` from the admin environment file
(`fiatless_admin`):

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -v email='owner@example.com' -v operator='your name' <<'SQL'
BEGIN;
INSERT INTO public.audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata)
SELECT gen_random_uuid(), 'admin_user', :'operator', 'admin_console.admin_users.twofa_reset',
       'admin_user', id, '{"via": "database"}'
  FROM public.admin_users WHERE email = :'email';
UPDATE public.admin_users SET twofa_secret = NULL WHERE email = :'email';
COMMIT;
SQL
```

It must print `INSERT 0 1` and `UPDATE 1`; zero rows means the email did not
match. Whoever signs in next with that password sets up the authenticator, so
sign in straight away, and change the password once in if anyone else might
know it.

## Documentation

- [Customizing AdminForth Branding](https://adminforth.dev/docs/tutorial/Customization/branding/)
- [Custom Field Rendering](https://adminforth.dev/docs/tutorial/Customization/customFieldRendering/)
- [Hooks](https://adminforth.dev/docs/tutorial/Customization/hooks/)
- [Custom Pages](https://adminforth.dev/docs/tutorial/Customization/customPages/)
