---
title: "Requirements and costs"
external: [jq]
---

# Requirements and costs

What you need before you start, the rule Fiatless holds for each, and what it costs.

## The host {#host}

| You need | Why | Without it |
|---|---|---|
| Docker Engine 28.0.0 or later | Fiatless ships as one image, and both its ports are published on 127.0.0.1 | Nothing runs; before 28.0.0, hosts on the same network segment reach the published ports past your TLS terminator, and the release contract names the old Engine |
| Docker Compose 2.40.3 or later, and `jq` | The production composition and its release contract | The contract names the tool it misses |
| A clock synced by NTP | Console sign-in codes, and the 5-minute window your receivers allow a webhook's signature | Sign-ins fail; receivers refuse deliveries |
| Disk for the database | The volume, or your database server, holds the ledger and the recent blocks of each network ([What it keeps of each chain](connect/database.md#blocks-it-keeps)) | PostgreSQL stops taking writes, and every lane with it |
| Inbound traffic only through your TLS terminator | Both ports are plain HTTP on loopback | Nothing reaches the install, which is the safe failure |

**Outbound**, the install connects to: each network's node; Tronscan if you run Tron; an Esplora index if you run
Bitcoin; your merchants' webhook URLs; the price sources, only with `RATES_ENABLED`; the console assistant's provider,
only with its key set; `https://chainid.network`, only when someone opens Add EVM chain; and your DNS resolvers.

## The database {#database}

PostgreSQL {{ facts.postgres_floor }} or later: `fiatless migrate` refuses an older server before it changes anything,
and the api refuses to start on one. The one image runs it on its volume. For real money run your own, with
point-in-time recovery ([Database](connect/database.md)).

## Each network {#networks}

A network runs once its seed is set: a fresh seed of its own, generated offline ([Custody](security/custody.md)), and
a node that answers what the scanner needs ([Nodes](connect/nodes.md)). A seed without a node, or a node on another
network, leaves that network out at start, named in `/readyz` to a key that holds `admin:metrics`, while the others
run.

## Costs {#costs}

Fiatless is free software, and the image needs no licence. What an install costs is what it runs on:

- **Nodes**, most of the cost. Each chain's Connect page lists the plans that serve it, what they cost a month and the
  date the price was read: [EVM nodes](connect/evm-nodes.md#providers), [Tron](connect/tron.md#providers),
  [Bitcoin, Solana and XRPL](connect/bitcoin-solana-xrpl.md). Your own nodes cost their servers instead.
- **The database**: a managed PostgreSQL with point-in-time recovery, or your own server and its backups
  ([Database](connect/database.md)).
- **The host** the image runs on, and the TLS terminator and monitoring around it.
- **Fees on chain**: each payout and sweep pays its network's fee, within the limits you set
  ([Payout fee policies](run/money-lanes.md#payout-policies)).

Check every price on the provider's own page before you buy: plans and prices change.
