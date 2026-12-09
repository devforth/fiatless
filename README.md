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

Fiatless runs as one image: PostgreSQL, the API and the console in one
container. No image is published yet, so build it from this repository:

```sh
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless .
```

Write a fresh testnet-only seed and a Sepolia node into `fiatless.env`, one
`NAME=value` a line, values bare: `ETHEREUM_WALLET_MNEMONIC` and
`ETHEREUM_NODE_URL`. Then run it:

```sh
docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
  -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
  -v fiatless-data:/var/lib/fiatless --env-file fiatless.env fiatless
docker logs fiatless
```

The log prints the first console password once. The console answers on
http://127.0.0.1:3500/admin/ and the API on http://127.0.0.1:8080, both on
loopback only. That password signs in once, to set your own; the sign-in with
your own one then sets up an authenticator app. The image generates the
database passwords, the webhook signing key and the console's keys on its
volume and never prints them.

[Deploy](application/frontend/docs-site/operate/install/deploy.md#one-image)
says what each option is for, and how to run real money: the production
composition with your own PostgreSQL, or the one image on a host nobody else
uses.

To work on Fiatless itself, the demo stack builds every part from this
checkout, on testnet only and with fixed demo credentials, so keep it on your
machine:

```sh
docker compose -f application/deploy/local/compose.yml up --build
```

Then follow the [API quickstart](application/frontend/docs-site/quickstart.md):
create an address, take a payment, send a payout.

## Documentation

- [API and webhooks](https://devforth.github.io/fiatless/): the docs site, with the API reference and the
  webhook events. Its source is [application/frontend/docs-site](application/frontend/docs-site/index.md);
  `npm ci && npm run dev` there serves it locally.
- [Operator docs](application/frontend/docs-site/operate/index.md): install,
  run, respond, and the [launch checklist](application/frontend/docs-site/operate/install/launch-checklist.md).
- [Alerts](application/frontend/docs-site/operate/alerts/index.md) and
  [Backups and recovery](application/frontend/docs-site/operate/run/backups-and-recovery.md): what each alert means
  and what to do, and how to back up and restore.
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
