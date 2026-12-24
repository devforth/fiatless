---
title: "Secrets"
---

# Secrets

Every secret an install holds: what the image generates and who can read it, what you supply, where each one goes so
that it stays out of logs and `docker inspect`, and how to change it.

## What the image generates {#generated}

On its first start the image generates the secrets below, each when the table says, writes each to its volume under
`/var/lib/fiatless/secrets`, and logs the file's name, never its value: `fiatless-start: generated webhook signing key
on the volume`. Later starts reuse the files. Where a setting names the secret, a value you set, as `<NAME>` or
`<NAME>_FILE`, is used instead, and the file is not made.

| File | What it is | Made when | Readable by |
|---|---|---|---|
| `postgres-password` | The password of `postgres`, the superuser of the image's own database | The image runs its own database | `postgres` |
| `schema-owner-password` | `fiatless_schema_owner`'s password | The image runs its own database | root, which hands it to `fiatless migrate` at each start |
| `runtime-password` | `fiatless_runtime`'s password | The image runs its own database | root, which writes it into `runtime-dsn` at each start |
| `runtime-dsn` | The api's `DATABASE_DSN` | The image runs its own database, at each start | `fiatless`, the api's user |
| `admin-password` | `fiatless_admin`'s password | The image runs its own database | root, which hands it to the console in its `DATABASE_URL` |
| `webhook-signing-key` | `WEBHOOK_SIGNING_KEY`, from which every webhook endpoint's secret derives | `WEBHOOK_SIGNING_KEY` is unset | `fiatless` |
| `adminforth-secret` | `ADMINFORTH_SECRET`, which signs the console's sessions | `ADMINFORTH_SECRET` is unset | `fiatless-console`, the console's user |
| `console-api-key` | The console's key to the api, which the api takes with `ledger:read`, `wallets:write`, `webhooks:manage`, `admin:sweep` and `admin:chains`. Not `payouts:write`: the console offers no **New payout**, and says so, until you give it a key of your own that holds it ([The console's own key](../run/access.md#console-key)). | `FIATLESS_API_KEY` is unset | `fiatless-console`; its digest, `console-api-key.sha256`, by `fiatless` |

Each file is mode 0400 and belongs to the one user that reads it, and the directory, root's, lists nothing to them.
The api, which also holds your seeds, and each `fiatless` command run a binary that is root's and execute-only, so
none of them is dumpable, from its first instruction: not even its own user can read its memory or environment. Root
reads everything, and so does whoever can run Docker on the host: keep real money on the production composition, each
part in a container of its own, or on a host nobody else uses ([The host's uids](../install/deploy.md#host-uids)).

The production composition generates nothing: each part runs on its own, with the settings you give it
([What you supply](#you-supply)).

### The first console password {#first-password}

None of the files above is ever printed. The one secret that is: on a database with no console account, the console
creates a security admin, `admin@fiatless.local` or `ADMINFORTH_BOOTSTRAP_EMAIL`, and prints its password once, to the
container log (`docker logs fiatless`). The database keeps only its hash. It signs in once, to set your own password,
and the next sign-in sets up an authenticator app. Unused, it stops working 24 hours after it was printed, and a start
after that prints a new one. A copy of the log you ship elsewhere keeps it, which is one more reason to sign in at once.

To choose it instead, set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD` (at least 16 characters,
not one short pattern repeated), and remove both once you have signed in: on a new database the console would make
the account again from them.

## What you supply {#you-supply}

| Secret | Settings | Notes |
|---|---|---|
| A seed for each network you run, and its passphrase if it has one | `ETHEREUM_WALLET_MNEMONIC`, `ETHEREUM_WALLET_PASSPHRASE`, and the same for `BSC`, `TRON`, `BITCOIN`, `SOLANA` and `XRPL` | Generated fresh and offline, never reused ([Custody](../security/custody.md)). The api holds it in its process and logs one warning per network at start to say so. |
| Node URLs, which often carry the provider's key | `ETHEREUM_NODE_URL`, `BSC_NODE_URL`, `BITCOIN_NODE_URL`, `SOLANA_NODE_URL`, `XRPL_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL` | [Nodes](nodes.md) |
| Provider keys and a node's password | `TRON_API_KEY`, `TRONSCAN_API_KEY`, `BITCOIN_NODE_PASSWORD` | [Tron](tron.md), [Bitcoin](bitcoin-solana-xrpl.md#bitcoin) |
| Your callers' API keys | `API_AUTH_KEYS_JSON`, which holds each key's SHA-256 digest and scopes, never the key | One key per caller: your backend, your metrics scraper ([Access](../run/access.md), [Monitoring](monitoring.md#metrics-key)). In the image, give none of them the id `fiatless-console`, which the console's own key takes. |
| An AI provider's key, for the console's assistant | `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` | Optional ([Optional services](optional-services.md#assistant)) |
| On the production composition, also what the image would generate | `WEBHOOK_SIGNING_KEY`, `ADMINFORTH_SECRET`, the console's `FIATLESS_API_KEY` with its digest in `API_AUTH_KEYS_JSON`, and the three [database roles' passwords](database.md#roles) | Generate them as below. |

`WEBHOOK_SIGNING_KEY` is required on every network: the api and every `fiatless` command but `migrate` refuse to start
without it, since with no key no merchant would hear of a payment or a payout. There is no mode with delivery off.

Generate a webhook signing key as unpadded base64url, at least 32 bytes, and every other generated secret as hex, each
straight into a file of its own:

```sh
umask 077
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' > webhook-signing-key
openssl rand -hex 32 | tr -d '\n' > adminforth-secret
```

## Where they go {#where-they-go}

**In a file of its own.** Each setting whose name ends in `_PASSWORD`, `_PASSPHRASE`, `_SECRET`, `_MNEMONIC`,
`_API_KEY`, `_KEYS_JSON`, `_HMAC_KEY`, `_SIGNING_KEY`, `_TOKEN`, `_DSN` or `_URL` also reads from a file: set
`<NAME>_FILE` to its path and leave `<NAME>` unset. The api and the console both read it so. The value then never
shows in `docker inspect`, which shows every environment value, and no quoting rule touches it; a trailing line break
is dropped. A part refuses to start, naming the setting, when both are set, or when the file is missing, unreadable by
the part's user, empty, or not a regular file of at most 64 KiB. On the production composition, the files go in the
three secrets directories it mounts at `/run/secrets/fiatless_api`, `/run/secrets/fiatless_admin` and
`/run/secrets/fiatless_migrate`.

**In a settings file**, mode 0400, which your secret store writes and nothing tracks:

- `docker run --env-file` reads each line as written. Write values bare: a quote becomes part of the value, and so do
  `$` and ` #`. A seed in quotes is refused as no seed phrase, which leaves its network out, but a passphrase in quotes
  is taken with its quotes, and derives other addresses than your wallet does
  ([Where settings live](../install/configuration.md#where-settings-live)).
- Compose's `env_file` expands `$` and cuts a bare value at ` #`: write each secret in single quotes, `KEY='value'`.
  Compose refuses a single-quoted value that holds a single quote, and its refusal prints the value from that quote on:
  treat that output as the secret, and change the secret if it reached a shared log.
- A value from `openssl rand -hex 32` is letters and digits, which every form reads alike.

**Never** in a tracked file, in a compose file's `environment:`, or on a command line, which the shell history and
the process list keep. Settings are read once, at start: after you change one, create the container again
(`docker compose up -d --force-recreate <service>`, or `docker rm` and `docker run` for the image); a restart keeps the
old environment.

## Change a secret {#rotate}

In the image, a generated secret is changed by removing its file and restarting: the start generates a new one, and
logs that it did.

```sh
docker exec -u 0 fiatless /bin/rm /var/lib/fiatless/secrets/runtime-password
docker restart fiatless
```

| Secret | How | What changes |
|---|---|---|
| A database role's password | The image: remove `schema-owner-password`, `runtime-password` or `admin-password` and restart; each start sets the roles' passwords from the files. Your own database: psql's `\password <role>`, then the part's setting or passfile, then create its container again. | Nothing else. |
| `postgres-password` | Leave it: the start signs in with it to set the other three, and the database keeps the password it was made with. A start on a volume that lost the file refuses rather than make a new one; put the old file back, or set a new password with the container stopped: `docker run --rm --user 0 -v fiatless-data:/var/lib/fiatless <image> reset-database-password`. A file you wrote yourself stops the start: `password authentication failed for user "postgres"`. | The database superuser's password, and nothing else. |
| `WEBHOOK_SIGNING_KEY` | Change it (the image: remove `webhook-signing-key`) and restart. Then rotate each endpoint's secret, with **Rotate secret** on the console's Webhooks page or `POST /api/v1/webhook-endpoints/{id}/rotate-secret`, and give each receiver its new one. | Every endpoint's secret derives from it, so every receiver's stops verifying at once. Their deliveries fail and are retried, and one that runs out of attempts can be replayed once the receiver has its new secret. To change one receiver's secret, rotate that endpoint alone. |
| The console's key | The image: remove `console-api-key` and restart. The production composition: as an API key of yours, below. | The api refuses the old key at once. |
| `ADMINFORTH_SECRET` | Change it (the image: remove `adminforth-secret`) and restart. | Every console session ends, and everyone signs in again. Accounts, passwords and authenticators stay. |
| An API key of yours | Add the new key's digest beside the old one in `API_AUTH_KEYS_JSON`, create the api's container again, move the caller to the new key, then remove the old entry and create it again ([Access](../run/access.md)). | |
| A node URL or a provider key | Change the setting and create the api's container again. | |
| A seed | Not by changing the setting: each network's treasury is bound to the address its seed derives, and another seed halts the network ([Treasury binding](../security/custody.md#treasury-binding)). A leaked seed is under [Compromise](../incidents/compromise.md). | |

## Verify {#verify}

```sh
# Each generated file, its owner and mode, never its value.
docker exec -u 0 fiatless /bin/ls -l /var/lib/fiatless/secrets
# What the image generated, from its log.
docker logs fiatless 2>&1 | grep 'fiatless-start: generated'
# The names in the container's environment, never their values: a secret you gave in a file shows as <NAME>_FILE.
docker inspect fiatless --format '{{range .Config.Env}}{{println .}}{{end}}' | cut -d= -f1
```

## When a secret leaks {#leaks}

Change it as above, then follow [Compromise](../incidents/compromise.md): what a leaked seed, key or password lets
someone do, and what to check.
