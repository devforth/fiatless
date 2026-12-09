---
title: "Configuration"
external: [NAME_FILE]
---

# Configuration

How Fiatless reads its settings, and the rules every setting follows. Every setting, with its default, is on
[Settings](../reference/settings.md).

## Where settings live {#where-settings-live}

**The one image** reads one file, the one you pass with `docker run --env-file`. On testnet it needs only your seeds and
your node URLs; everything else has a default. What an install needs and you leave unset (the database roles'
passwords, `WEBHOOK_SIGNING_KEY`, the console's `ADMINFORTH_SECRET` and its API key) the image generates on its first
start and keeps on its volume, under `/var/lib/fiatless/secrets`, each file readable only by the part that uses it,
and never prints ([Secrets](../connect/secrets.md)). Back the volume up with the database: a lost
`WEBHOOK_SIGNING_KEY` changes every webhook endpoint's secret.

Docker reads that file literally: each line is `NAME=value`, a line starting with `#` is a comment, and nothing else
is interpreted. Quotes stay part of the value, and so do `$` and ` #`. Write every value bare:

```sh
MODE=testnet
ETHEREUM_WALLET_MNEMONIC=<a fresh testnet-only seed: its words, separated by single spaces>
ETHEREUM_NODE_URL=https://<your Sepolia node>
```

A seed written in quotes is refused, naming its setting, but a wallet passphrase is not: written `'like this'`, it
keeps its quotes and derives another treasury, which the first start binds. Check each treasury before you fund it
([Treasuries](launch-checklist.md#bind-treasuries)).

**The production composition** reads three files: the deployment inputs you pass with `--env-file` (the image, the
ports, the paths of the other two and of the secrets directories), the api's settings (`FIATLESS_API_ENV_FILE`) and
the console's (`FIATLESS_ADMIN_ENV_FILE`). [production.env.reference](../../../../deploy/production/production.env.reference)
is the template for all three, in sections A, B and C, and says what each setting does. Compose reads the api's and
the console's files as env files, which it does interpret: it expands `$` in a value written bare or in double quotes
(a `$name` it cannot resolve becomes empty, with only a warning) and cuts a bare value at ` #`. A secret holding either
reaches the process changed, and nothing names the cause. Write each secret there single-quoted, `NAME='value'`,
which compose passes as written, and keep `'` out of secrets: compose refuses a file with a stray quote and prints the
value from it on, so treat that output as the secret and rotate it if it reached a shared log. Or generate every
secret from `[A-Za-z0-9._-]` alone. In the deployment inputs file keep `FIATLESS_MIGRATION_DATABASE_URL` unquoted,
with a password from that set: [Forcing the recorded version](deploy.md#forcing-the-recorded-version) reads that line
with `sed`, which would keep the quotes.

## Secrets {#secrets}

Seeds, node URLs that carry a provider key, API key digests, database passwords and the console's secret come from
your secret store, rendered into the settings at deploy time, never into a tracked file and never with `-e` on a
command line, where the host's process list and your shell history keep it. A setting whose name ends in `_URL`,
`_MNEMONIC`, `_PASSPHRASE`, `_PASSWORD`, `_API_KEY`, `_SECRET`, `_SIGNING_KEY`, `_HMAC_KEY`, `_KEYS_JSON`, `_DSN` or
`_TOKEN` can
instead name a file: `NAME_FILE=/run/secrets/<dir>/<file>`. `docker inspect` then shows the path, not the value, no
quoting rule applies to the file, and a line break at its end is dropped. A setting and its `_FILE` form both set are
refused. What each secret is, where it goes and how to rotate it is under
[Secrets](../connect/secrets.md).

## MODE {#mode}

`MODE` is `testnet` (the default) or `mainnet`, exactly. It chooses the networks and how each derives its addresses;
any other value stops the api before it opens the database. Everything else works the same in both modes: every
console door, every refusal at start, every default. One rule differs in this release: on mainnet a node, index or
explorer URL must be `https://` unless it is a literal loopback or private address
([Transport](../connect/nodes.md#transport)).

## Applying a change {#apply-a-change}

Every part reads its settings once, when it starts. After a change, start a new container with the new settings:

- **The one image:** remove the container and run it again with the same `docker run` line. The volume keeps the
  database and the generated secrets.

  ```sh
  docker rm -f fiatless
  docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
    -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
    -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
  ```

- **The production composition:** recreate the service whose settings changed:

  ```sh
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
  ```

  Only `--force-recreate` applies every kind of change: a `restart` keeps the old environment file's values, and a
  plain `up -d` sees no change when only a `NAME_FILE` secret file changed, answers `Running` and keeps the old value.

## Placeholders {#placeholders}

`production.env.reference` writes each endpoint you must supply as `REPLACE-WITH-OPERATOR`. No process starts, on any
network, while a setting still holds it: the refusal names every such setting. Set each to your own value, or empty
the settings of a network you do not run, then start again.

## A setting refused at start {#refusals}

A setting written wrong stops the part that reads it, or leaves out only the network it belongs to:

- **The whole api stops** on what every network needs: `MODE`, the database connection, `API_AUTH_KEYS_JSON`,
  `WEBHOOK_SIGNING_KEY`, a placeholder. The log names the setting.
- **One network is left out** on what only it needs: its seed, its node, its depth, its rate. The other networks
  start, and `/readyz` answers `degraded`, its `chains` check naming the network, the setting and why
  ([A network left out](deploy.md#a-network-left-out)).
- **The console stops** on its own settings: `DATABASE_URL`, `ADMINFORTH_SECRET`, a weak first password.
