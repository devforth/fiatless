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

When the console cannot open it (the last security admin lost theirs, a lost
password with nobody to set one, full access saved away), use the database
doors in [the console access runbook](../../../docs/runbooks/console-access.md).

## Documentation

- [Customizing AdminForth Branding](https://adminforth.dev/docs/tutorial/Customization/branding/)
- [Custom Field Rendering](https://adminforth.dev/docs/tutorial/Customization/customFieldRendering/)
- [Hooks](https://adminforth.dev/docs/tutorial/Customization/hooks/)
- [Custom Pages](https://adminforth.dev/docs/tutorial/Customization/customPages/)
