---
title: "Secrets"
---

# Secrets

Which secrets an install holds, where each one goes, and how to change it.

## What the image generates {#generated}

On its first start the one image makes these files on its volume, under `/var/lib/fiatless/secrets`. It logs each file's
name, never its value. A value you set yourself is used instead.

| File | What it is |
|---|---|
| `postgres-password`, `schema-owner-password`, `runtime-password`, `admin-password` | The passwords of the image's own database, with `runtime-dsn`, the api's connection |
| `webhook-signing-key` | `WEBHOOK_SIGNING_KEY`, from which every webhook endpoint's secret derives |
| `adminforth-secret` | `ADMINFORTH_SECRET`, which signs the console's sessions |
| `console-api-key` | The console's own key to the api. It cannot create payouts ([The console's key](../run/access.md#console-key)) |

Only the part that needs a file can read it. Root, and whoever runs Docker on the host, reads them all.

The production composition generates nothing: you supply every secret.

### The first console password {#first-password}

On a database with no console account, the console creates `admin@fiatless.local` and prints its password once, to the
container log (`docker logs fiatless`). It signs in once, to set your own password; the next sign-in sets up an
authenticator app. Unused, it stops working after 24 hours, and the next start prints a new one.

To choose it yourself, set `ADMINFORTH_BOOTSTRAP_EMAIL` and `ADMINFORTH_BOOTSTRAP_PASSWORD` (at least 16 characters).
Remove both once you have signed in.

## What you supply {#you-supply}

| Secret | Settings |
|---|---|
| A seed for each network you run, generated fresh and offline ([Custody](../security/custody.md#make-a-seed)) | `ETHEREUM_WALLET_MNEMONIC`, `ETHEREUM_WALLET_PASSPHRASE`, and the same for `BSC`, `TRON`, `BITCOIN`, `SOLANA` and `XRPL` |
| Node URLs, which often carry a provider's key | `ETHEREUM_NODE_URL` and the others on [Nodes](nodes.md#what-each-network-needs) |
| Provider keys and a node's password | `TRON_API_KEY`, `TRONSCAN_API_KEY`, `BITCOIN_NODE_PASSWORD` |
| Your callers' API keys, as digests. One key per caller ([API keys](../run/access.md#api-keys)) | `API_AUTH_KEYS_JSON` |
| Optional: an AI provider's key for the console's assistant | `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` |
| On the production composition, also | `WEBHOOK_SIGNING_KEY`, `ADMINFORTH_SECRET`, `FIATLESS_API_KEY` for the console, with its digest in `API_AUTH_KEYS_JSON`, and the [database roles' passwords](database.md#roles) |

Generate a webhook signing key as unpadded base64url, and every other secret as hex, each into a file of its own:

```sh
umask 077
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n' > webhook-signing-key
openssl rand -hex 32 | tr -d '\n' > adminforth-secret
```

## Where they go {#where-they-go}

**In a file of its own, the best place.** Set `<NAME>_FILE` to the file's path and leave `<NAME>` unset. `docker inspect`
then shows the path, not the value, and no quoting rule applies. It works for each setting whose name ends in `_URL`,
`_DSN`, `_MNEMONIC`, `_PASSPHRASE`, `_PASSWORD`, `_API_KEY`, `_SECRET`, `_SIGNING_KEY`, `_HMAC_KEY`, `_KEYS_JSON` or
`_TOKEN`. The production composition mounts three directories for these files: `/run/secrets/fiatless_api`,
`/run/secrets/fiatless_admin` and `/run/secrets/fiatless_migrate`.

**In a settings file**, mode 0400, which your secret store writes. The quoting differs:

- `docker run --env-file` takes each line as written: use no quotes. A passphrase in quotes keeps them and derives other
  addresses.
- Compose's `env_file` expands `$` and cuts a bare value at ` #`: write each secret in single quotes, `NAME='value'`,
  and keep `'` out of secrets. When compose refuses such a file it prints the value, so change that secret.

**Never** in a tracked file, or on a command line, which the shell history and the process list keep.

## Change a secret {#rotate}

Settings are read once, at start: after a change, create the container again
([Applying a change](../install/configuration.md#apply-a-change)). To change a secret the image generated, remove its
file and restart; the start makes a new one:

```sh
docker exec -u 0 fiatless /bin/rm /var/lib/fiatless/secrets/runtime-password
docker restart fiatless
```

| Secret | What to know |
|---|---|
| A database role's password | On your own database, run psql's `\password <role>`, then change the part's setting or passfile |
| `postgres-password` | Do not remove it: the start needs it to sign in. If the volume lost it, stop the container and run `docker run --rm --user 0 -v fiatless-data:/var/lib/fiatless <image> reset-database-password` |
| `WEBHOOK_SIGNING_KEY` | Every receiver's signature check fails at once. Then rotate each endpoint with **Rotate secret** on the console's Webhooks page, and give each receiver its new secret. To change one receiver's secret, rotate that endpoint alone |
| The console's key | The api refuses the old key at once |
| `ADMINFORTH_SECRET` | Everyone signs in to the console again |
| An API key of yours | Add the new digest beside the old one in `API_AUTH_KEYS_JSON`, move the caller to the new key, then remove the old digest |
| A seed | Never by changing the setting: each treasury is bound to its seed, and another seed halts the network ([Treasury binding](../security/custody.md#treasury-binding)) |

After a leak, change the secret, then follow [Compromise](../incidents/compromise.md).
