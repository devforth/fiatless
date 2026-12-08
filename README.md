# Fiatless

Fiatless is an open-source (MIT) self-hosted crypto payment gateway: every
line that touches your keys and your money is code you can read. Your backend
asks it for a deposit address per customer, receives a signed webhook when a
payment confirms, and pays out from a treasury you control. One install takes
payments on Bitcoin, Ethereum, BNB Smart Chain and other EVM networks you add,
TRON, Solana and XRPL, with ERC-20 and TRC-20 tokens such as USDT and USDC on
the chains that carry them; payouts and sweeps run on every one of these
networks. Custody stays with the operator: every address is derived from the
operator's own seeds and every payout is signed on the operator's server, so no
third party holds keys or money. Every movement lands in an append-only ledger
that is checked against what the chain holds, and operators work in a console
with roles, mandatory two-factor sign-in and an audit log.

Which coins and tokens each network carries:
[networks and assets](application/frontend/docs-site/networks-and-assets.md).

Fiatless believes the nodes you connect, so run your own or use providers you
trust ([Nodes](application/frontend/docs-site/operate/connect/nodes.md#trust-model)
says what each network needs and which plans serve it). EVM nodes must
answer `debug_traceBlockByNumber` or `trace_block`, on every network: the
scanner waits for one and credits nothing on a network whose node answers
neither.

## Quick start

There is no published image yet: the local stack builds from this repository.
It runs on testnet only and ships fixed demo credentials, so keep it on your
machine.

```sh
docker compose -f application/deploy/local/compose.yml up --build
```

The stack binds every port to 127.0.0.1 only: the API listens on
http://127.0.0.1:8080 and the console on http://127.0.0.1:3500/admin/. The
console prints its first administrator's password once, to its log:

```sh
docker compose -f application/deploy/local/compose.yml logs admin
```

That password signs in once, to set your own. The sign-in with your own one
then sets up an authenticator app.

No network runs until it has a seed and a node. To run the public testnets
(Tron Nile, Ethereum Sepolia, BSC testnet, XRPL testnet, and Bitcoin signet on
its own `bitcoind`), put fresh testnet-only seeds in
`application/deploy/local/.env` as `TRON_WALLET_MNEMONIC` and
`ETHEREUM_WALLET_MNEMONIC`, then start the stack with the testnet override:

```sh
cd application/deploy/local
docker compose -f compose.yml -f nile.override.yml up -d --build
```

The override hands those seeds to the container's environment, where
`docker inspect` shows them, so never put a mainnet seed there. On mainnet,
name each seed's file in its `_FILE` setting (`TRON_WALLET_MNEMONIC_FILE` and
the like), which keeps it out of `docker inspect`, as the
[production deploy runbook](docs/runbooks/production-deploy-and-rollback.md)
describes.

Then follow the [API quickstart](application/frontend/docs-site/quickstart.md):
create an address, take a payment, send a payout.

## Documentation

- [API and webhooks](https://devforth.github.io/fiatless/): the docs site, with the API reference and the
  webhook events. Its source is [application/frontend/docs-site](application/frontend/docs-site/index.md);
  `npm ci && npm run dev` there serves it locally.
- [Runbooks](docs/runbooks): deploy, backups, nodes, recovery, and the
  [mainnet launch checklist](docs/runbooks/mainnet-launch-checklist.md).
- [`.env.example`](.env.example): every setting.

## Repository

| Path | What |
|---|---|
| `application/backend` | Go API, chain scanners, payout lanes, CLI and migrations |
| `application/frontend/admin-app` | The operator console (AdminForth) |
| `application/frontend/docs-site` | The docs site (VitePress) |
| `application/deploy` | Dockerfile and Compose files |
| `docs/runbooks` | Operator runbooks |

## Security, contributing, license

- Report a vulnerability privately, as [SECURITY.md](.github/SECURITY.md) says.
- [CONTRIBUTING.md](CONTRIBUTING.md): tests, family rules and the CI gate.
- [MIT](LICENSE), Copyright (c) Devforth.io.
