---
title: "Overview"
---

# Overview

What a Fiatless install is, how to start one, and what you connect to it.

## Start in one command {#quick-start}

Fiatless ships as one image. For a test network it needs a seed and a node; everything else has a default.

1. Write `fiatless.env`, one `NAME=value` a line, with no quotes:

   ```sh
   ETHEREUM_WALLET_MNEMONIC=<a fresh testnet-only seed: its words, separated by single spaces>
   ETHEREUM_NODE_URL=https://<your Sepolia node>
   ```

   The node must answer traces ([EVM nodes](connect/evm-nodes.md#node-requirements)). Every other network takes its seed
   and node the same way ([Nodes](connect/nodes.md#what-each-network-needs)).

2. Run it:

   ```sh
   docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
     --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
     -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
     -v fiatless-data:/var/lib/fiatless --env-file fiatless.env <image>
   ```

   `<image>` is a release's image, or the one you built ([Build the image](install/deploy.md#build)). It starts
   PostgreSQL on the volume, creates the schema, and starts the api and the console. It generates every secret you did
   not set.

3. Read the first console password, printed once, and sign in at `http://127.0.0.1:3500/admin/`:

   ```sh
   docker logs fiatless
   ```

   It signs in once, to set your own password. The next sign-in sets up an authenticator app.

4. Check the API at `http://127.0.0.1:8080/readyz`. It answers `ready` once every network you set runs. If it answers
   `degraded`, see [Reading a start](install/deploy.md#reading-a-start).

Then follow the [API quickstart](../quickstart.md): create an address, take a payment, send a payout.

## What runs {#what-runs}

| Part | What it does |
|---|---|
| The api | The merchant API, the chain scanners, payouts and sweeps, the operator commands. It holds the seeds |
| The console | Payments, payouts, networks, users and the audit log, for your people |
| `fiatless migrate` | Applies the schema before the api starts |
| PostgreSQL {{ facts.postgres_floor }} | The ledger and everything else |

One install serves one merchant.

## Real money {#real-money}

A client of DevForth, which makes Fiatless, runs it on main networks with real money.

Real money runs the production composition: the same image as separate containers, beside your own PostgreSQL
([Deploy](install/deploy.md#composition)). The one image will do on a host nobody else uses, since whoever runs Docker
there reaches the seeds. Either way, work through the [launch checklist](install/launch-checklist.md) before the first
real deposit.

## Requirements {#requirements}

| You need | Why |
|---|---|
| Docker Engine 28.0.0 or later | An older one lets your network's other hosts reach the two loopback ports |
| Docker Compose v2 | For the production composition only |
| A clock synced by NTP | Sign-in codes and webhook signatures depend on the time |
| A node for each network ([Nodes](connect/nodes.md)) | Fiatless reads every block from it and believes what it says |
| A fresh seed for each network ([Custody](security/custody.md#make-a-seed)) | It controls the network's money |
| For real money, PostgreSQL {{ facts.postgres_floor }} or later with point-in-time recovery ([Database](connect/database.md)) | Fiatless ships no backup tooling |
| For real money, a TLS proxy ([TLS and the proxy](connect/tls-proxy.md)) | Both ports are plain HTTP, and the api has no rate limit |
| For real money, Prometheus ([Monitoring](connect/monitoring.md)) | Fiatless ships alert rules and notifies nobody itself |

**Outbound**, the install connects to its nodes, to Tronscan for Tron, to an Esplora index for Bitcoin, to your webhook
URLs, and to the price sources and the assistant's provider if you turn them on.

**Costs.** Fiatless is free software. Nodes are most of what you pay for: each network's Connect page lists plans and
prices. Payouts and sweeps also pay their network's fees.

[Known debts and roadmap](architecture/known-debts.md) says what is not built, such as an external signer.
