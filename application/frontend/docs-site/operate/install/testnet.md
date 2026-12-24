---
title: "Testnet"
---

# Testnet

Rehearse an install on test networks before it takes real money.

## Rehearse on testnet {#rehearse}

A testnet install runs the same code as a mainnet one. Use the settings you mean to use on mainnet, with `MODE=testnet`,
testnet seeds and testnet nodes:

1. Run the one image as the [quick start](../index.md#quick-start) does, or the production composition as
   [Deploy](deploy.md) does.
2. Follow the [launch checklist](launch-checklist.md) on Tron Nile, Ethereum Sepolia and BSC testnet. Fund the treasuries
   from a faucet.
3. Take test deposits, send test payouts, let the sweeps run, and watch each alert you route.
4. Rehearse a restore ([Backups and recovery](../run/backups-and-recovery.md)) and a rollback
   ([Rollback](deploy.md#rollback)).

Never reuse a testnet seed on mainnet. A deposit on Sepolia takes about 13 minutes to confirm; for a rehearsal you may
lower the depth on the network's page.

## The demo stack {#demo-stack}

`application/deploy/local/compose.yml` runs Fiatless from source on a developer's own machine. Its API key and its
database passwords are fixed and public, so use testnet seeds only, and never open it to others:

```sh
docker compose -f application/deploy/local/compose.yml up --build
docker compose -f application/deploy/local/compose.yml logs admin    # the console's first password
```

`nile.override.yml` beside it runs the public test networks, with seeds from the gitignored
`application/deploy/local/.env`. Those seeds show in `docker inspect`: never put a mainnet seed there.
