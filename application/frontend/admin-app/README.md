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

The console image is the `admin-runtime` target of
[application/deploy/Dockerfile](../../deploy/Dockerfile), built from the
repository root:

```bash
docker build --target admin-runtime --file application/deploy/Dockerfile --tag fiatless-admin .
```

It carries the console's SPA built, with and without the assistant, so a start
installs and builds nothing. The production composition and its settings are in
[the production deploy runbook](../../../docs/runbooks/production-deploy-and-rollback.md).

## Two-factor sign-in

Every account signs in with its password and a code from an authenticator app.
There is no skip. An account with no authenticator, the bootstrap account
included, sets one up at its next sign-in.

A new or changed password needs at least 12 characters, with an uppercase
letter, a lowercase letter and a digit. A shorter one set earlier still signs
in until it is changed.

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

## Documentation

- [Customizing AdminForth Branding](https://adminforth.dev/docs/tutorial/Customization/branding/)
- [Custom Field Rendering](https://adminforth.dev/docs/tutorial/Customization/customFieldRendering/)
- [Hooks](https://adminforth.dev/docs/tutorial/Customization/hooks/)
- [Custom Pages](https://adminforth.dev/docs/tutorial/Customization/customPages/)
