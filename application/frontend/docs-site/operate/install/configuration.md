---
title: "Configuration"
external: [NAME_FILE]
---

# Configuration

How Fiatless reads its settings. Every setting, with its default, is on [Settings](../reference/settings.md).

## Where settings live {#where-settings-live}

**The one image** reads one file, passed with `docker run --env-file`. It needs only your seeds and your node URLs;
the image generates the rest on its volume ([Secrets](../connect/secrets.md#generated)). Docker takes each line as
written, so use no quotes:

```sh
MODE=testnet
ETHEREUM_WALLET_MNEMONIC=<a fresh testnet-only seed: its words, separated by single spaces>
ETHEREUM_NODE_URL=https://<your Sepolia node>
```

**The production composition** reads three files, all from one template,
[production.env.reference](../../../../deploy/production/production.env.reference):

| File | Holds |
|---|---|
| The operator file, passed with `--env-file` (section A) | The image, the ports, and the paths of the other files and directories |
| `FIATLESS_API_ENV_FILE` (section B) | The api's settings |
| `FIATLESS_ADMIN_ENV_FILE` (section C) | The console's settings |

Compose expands `$` in the last two and cuts a bare value at ` #`, so write each secret there in single quotes:
`NAME='value'`.

## Secrets {#secrets}

Seeds, node URLs, keys and passwords come from your secret store. Never keep them in a tracked file, and never pass them
with `-e`. A secret's setting can name a file instead: `NAME_FILE=/run/secrets/<dir>/<file>`. Set a setting or its
`_FILE` form, not both. [Secrets](../connect/secrets.md) says what each one is and how to change it.

## MODE {#mode}

`MODE` is `testnet` (the default) or `mainnet`. It chooses the networks and how addresses are derived. Everything else
works the same, with one exception: on mainnet a node URL must be `https://` unless it names a loopback or private
address ([Transport](../connect/nodes.md#transport)).

## HOLD_PAYMENTS {#hold-payments}

With `HOLD_PAYMENTS=true`, a confirmed customer payment waits at the customer's address until the merchant releases it
([Held payments](../../held-payments.md)). It is `false` by default. Before you turn it on, the merchant's webhook handler
must know `held_payment_id`, or it credits a payment that still waits. Give every api the same value. Turning it off
releases nothing: a payment that already waits still needs its answer.

## Applying a change {#apply-a-change}

Every part reads its settings once, when it starts. After a change, create a new container: a restart keeps the old
values.

- **The one image.** Remove the container and run it again with the same line. The volume keeps the database and the
  generated secrets.

  ```sh
  docker rm -f fiatless
  docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
    --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
    -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
    -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
  ```

- **The production composition.** Recreate the service whose settings changed, `api` or `admin`:

  ```sh
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
  ```

  **A changed secret needs `--force-recreate`.** A plain `up -d` does not see that a secret's file changed: it answers
  `Running`, and the api goes on with the old secret.

## Placeholders {#placeholders}

`production.env.reference` writes each endpoint you must supply as `REPLACE-WITH-OPERATOR`. Nothing starts while a
setting still holds it, and the refusal names each one. Set each to your own value, or empty the settings of a network
you do not run.

## A setting refused at start {#refusals}

- **The whole api stops** on what every network needs: `MODE`, the database, `API_AUTH_KEYS_JSON`,
  `WEBHOOK_SIGNING_KEY`, a placeholder. The log names the setting.
- **One network is left out** on what only it needs: its seed, node or rate. The others run, and `/readyz` names the
  network and the setting ([A network left out](deploy.md#a-network-left-out)).
- **The console stops** on its own settings: `DATABASE_URL`, `ADMINFORTH_SECRET`, a weak first password.
