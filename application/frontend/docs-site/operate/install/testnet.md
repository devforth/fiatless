---
title: "Testnet"
---

# Testnet

Rehearse an install on test networks before it takes real money, and try the demo stack.

## Rehearse on testnet {#rehearse}

A testnet install runs the same code as a mainnet one: every console door, every refusal at start and every default
is the same in both modes ([MODE](configuration.md#mode)). So walk the whole install on testnet first, with the
settings you mean to use on mainnet, only `MODE=testnet`, testnet seeds and testnet nodes in their place:

1. Run the one image as the [quick start](../index.md#quick-start) does, or the production composition as
   [Deploy](deploy.md) does.
2. Follow the [launch checklist](launch-checklist.md) on the test networks: Nile for Tron, Sepolia for Ethereum, BSC
   testnet for BSC. Fund the treasuries from a faucet.
3. Take test deposits, send test payouts, let the sweeps run, and watch each alert you route.
4. Rehearse a restore ([Backups and recovery](../run/backups-and-recovery.md)) and a rollback
   ([Rollback](deploy.md#rollback)).

Never reuse a testnet seed on mainnet: testnet seeds sit in more places than a mainnet seed may. Each network's
testnet starts at the same confirmation depth as its mainnet unless you set it lower
([Confirmation depths](../run/confirmation-depths.md)): Sepolia at 64 takes about 13 minutes a deposit, so a rehearsal
may set `ETHEREUM_CANONICAL_CONFIRMATIONS` lower before the network's first start.

One rule differs: on a test network a node URL may be plain `http://` to a public host
([Transport](../connect/nodes.md#transport)). Use TLS there anyway.

## Add an EVM network {#add-an-evm-network}

A network added from the console (Networks, **Add**, then **Add EVM chain**) works the same on mainnet and testnet,
and none has run on mainnet yet: add it on its testnet first. What the api needs for it, the dialog's steps and how
to check it are under [Networks added from the console](../connect/evm-nodes.md#dynamic-networks).

## The demo stack {#demo-stack}

The repository's `application/deploy/local/compose.yml` runs Fiatless from source on one machine: PostgreSQL, the role
bootstrap, the migrate job, the api and the console, each in its own container, built from the checkout. It is for a
developer at that machine. Its API key, its database's superuser password and its role passwords are fixed and public,
so keep it to testnet seeds and to your own machine:

```sh
docker compose -f application/deploy/local/compose.yml up --build
```

Its console prints its first password to its log:

```sh
docker compose -f application/deploy/local/compose.yml logs admin
```

`nile.override.yml` beside it runs the public test networks (Tron Nile, Ethereum Sepolia, BSC testnet, XRPL testnet,
and Bitcoin signet on a `bitcoind` of its own) with seeds from the gitignored `application/deploy/local/.env`. It
hands those seeds to the container's environment, where `docker inspect` shows them, so never put a mainnet seed
there. Its api runs under an init, with a health check Docker runs inside its container, both as the api's uid and
holding every setting, so any process of that uid on the machine reads the seeds too: the demo stack is for test
networks and trying Fiatless out only, and real funds run under the production composition
([What it guarantees](deploy.md#guarantees)).

The release contract refuses the demo stack's credentials on every production surface, and an override that would turn
it to mainnet. To run Fiatless anywhere but your own machine, run the image: it generates every credential on its own
volume and prints none.
