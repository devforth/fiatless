---
title: "Overview"
---

# Overview

What a Fiatless install is, how to start one in a minute, what you connect around it, and the order to read these
pages.

## Start in one command {#quick-start}

Fiatless ships as one image. With a seed and a node it runs a test network; everything else has a default.

1. Write `fiatless.env`, one `NAME=value` a line, values bare, no quotes: a fresh testnet-only seed in
   `ETHEREUM_WALLET_MNEMONIC`, its words separated by single spaces, and a Sepolia node in `ETHEREUM_NODE_URL`. Every
   network you run takes its seed and its node the same way ([Nodes](connect/nodes.md#what-each-network-needs)).
   `MODE` is `testnet` unless you set it; with `MODE=mainnet` and mainnet nodes the same steps start a mainnet install,
   and [Real money](#real-money) says what to settle first.

2. Run it:

   ```sh
   docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
     --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
     -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
     -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
   ```

   `<image>` is the image you built ([Build the images](install/build-images.md)) or a release's. It starts PostgreSQL
   on the volume, migrates it, and starts the API and the console; the database passwords, the webhook signing key and
   the console's keys are generated on the volume and never printed ([Deploy](install/deploy.md#one-image) says why each
   option is there).

3. Read the first console password, printed once, and sign in at `http://127.0.0.1:3500/admin/`:

   ```sh
   docker logs fiatless
   ```

   The password signs in once, to set your own; the next sign-in sets up an authenticator app. The API answers at
   `http://127.0.0.1:8080`, and its `/readyz` answers `ready` once every network you configured runs; which one did
   not, and why, it tells a key that holds `admin:metrics` ([Reading a start](install/deploy.md#reading-a-start)).

Then follow the [API quickstart](../quickstart.md): create an address, take a payment, send a payout.

Both ports listen on the host's loopback only and speak plain HTTP. To reach them from elsewhere, put a TLS terminator
in front ([TLS proxy](connect/tls-proxy.md)).

## What runs {#what-runs}

| Part | What it does |
|---|---|
| The api | The merchant API, the chain scanners, the payout and sweep lanes, the operator commands. It holds the seeds. |
| The console | The operator console: payments, payouts, networks, cases, users, the audit log. Every account signs in with a password and an authenticator code. |
| `fiatless migrate` | Applies the schema: at every start of the one image, or as the production composition's migrate job. |
| PostgreSQL {{ facts.postgres_floor }} | The ledger and everything else. Embedded in the one image, or your own. |

One install serves one merchant: one ledger, and one treasury per network.

**The one image** runs all of them in one container on one volume, each part as a user of its own. **The production
composition** runs the same image as three containers, the migrate job, the api and the console, beside your own
PostgreSQL ([Deploy](install/deploy.md)).

## Real money {#real-money}

Whoever runs Docker on the host reaches every part of the one image, its settings and its volume, seeds included. Real
money runs the production composition, each part in a container of its own with your own PostgreSQL, or the one image
on a host nobody else uses ([The host's uids](install/deploy.md#host-uids)). Either way, work through the
[launch checklist](install/launch-checklist.md) before the first real deposit.

## What you connect {#what-you-connect}

| You provide | Why | Page |
|---|---|---|
| A node per network | Fiatless reads every block from it and believes what it says | [Nodes](connect/nodes.md) |
| PostgreSQL {{ facts.postgres_floor }} or later with point-in-time recovery, for real money | The ledger; Fiatless ships no backup tooling | [Database](connect/database.md) |
| A secret store | Seeds and keys reach the api from it, never from a tracked file | [Secrets](connect/secrets.md) |
| A TLS terminator | Both ports are plain HTTP on loopback | [TLS proxy](connect/tls-proxy.md) |
| Monitoring | Fiatless exposes metrics and alert rules; it notifies nobody itself | [Monitoring](connect/monitoring.md) |

## What Fiatless does not do {#not-included}

| Not included | What to do instead |
|---|---|
| Backups | Your database's point-in-time recovery ([Backups and recovery](run/backups-and-recovery.md)) |
| An API rate limit | Limit requests at your TLS terminator or proxy |
| Sending alerts | Load its rules into your Prometheus and route them to a person ([Monitoring](connect/monitoring.md)) |
| An external signer (MPC, an HSM, a signing service) | Not in this release: the api holds the seeds, so keep its host to the people who may move the funds |
| A second approver for a payout | One person approves a held payout ([Payout approval](run/money-lanes.md#payout-approval)) |
| Several merchants on one install | One install per merchant |

[Known debts and roadmap](architecture/known-debts.md) says what later releases may add.

## Reading order {#reading-order}

1. [Requirements and costs](requirements.md), then the Connect pages for the networks you run.
2. Install: [Build the images](install/build-images.md), [Configuration](install/configuration.md),
   [Deploy](install/deploy.md), then the [launch checklist](install/launch-checklist.md). Rehearse it all on
   [Testnet](install/testnet.md) first.
3. Run: [Tokens](run/tokens.md), [Payouts and sweeps](run/money-lanes.md),
   [Confirmation depths](run/confirmation-depths.md), [Access](run/access.md), [Releases](run/releases.md).
4. Respond: the [alerts](alerts/index.md), the incidents, and [Troubleshooting](troubleshooting.md).
