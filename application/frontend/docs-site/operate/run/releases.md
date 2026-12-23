---
title: "Releases"
---

# Releases

Every version so far is a pre-release, `1.0.0-pre.N`. A pre-release may change anything, and no compatibility between
two of them is promised. Read a version's notes on [GitHub](https://github.com/devforth/fiatless/releases) before you
deploy it ([Upgrades](../install/deploy.md#upgrades)): they list its features, fixes and performance changes.

An image's tag is its version, and `latest` is the newest pre-release until a full release exists. For real money, pin
the image by its digest ([Deploy](../install/deploy.md)), not by `latest`.

The schema only moves forward: to go back past a version that changed it, restore the backup you took before the upgrade
([Rollback](../install/deploy.md#rollback)).

## The first release {#first-release}

One image, `FIATLESS_IMAGE`, runs every part. It needs PostgreSQL
{{ facts.postgres_floor }} or later ([PostgreSQL versions](../install/deploy.md#postgresql-versions)), and behaves the
same on mainnet and testnet, the node transport rule apart ([MODE](../install/configuration.md#mode)).

A new install builds its schema at its first start. A database from a build before the schema's baseline is not
upgraded: `fiatless migrate` refuses it, and the install starts on a new one
([A new database](../install/deploy.md#new-database)).

**Known limits.**

- The api holds the seeds: no external signer (MPC, an HSM or a signing service) yet.
- One person approves a held payout; there is no second approver.
- Fiatless notifies nobody by itself: route its alert rules to a person ([Monitoring](../connect/monitoring.md)).
- The API limits no request rate: limit it at your TLS terminator.
- One merchant per install.
- Bitcoin, Solana and XRPL payouts and sweeps have passed acceptance on their test networks only.
