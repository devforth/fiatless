# Fiatless

Fiatless is an open-source (MIT) self-hosted crypto payment gateway: every
line that touches your keys and your money is code you can read. Your backend
asks it for a deposit address per customer, receives a signed webhook when a
payment confirms, and pays out from a treasury you control. One install takes
payments on Bitcoin, Ethereum mainnet and its L2s (such as Arbitrum, Base,
Optimism and Linea), other EVM chains (such as BNB Smart Chain and Polygon),
TRON, Solana and XRPL, with ERC-20 and TRC-20 tokens such as USDT and USDC on
the chains that carry them; payouts and sweeps run on every one of these
networks. Ethereum mainnet and BNB Smart Chain are built in; each other EVM
chain is one setting. Solana support is early and has known issues.
A client of DevForth, which makes Fiatless, runs it on main networks with real
money.
Custody stays with the operator: every address is derived from the
operator's own seeds and every payout is signed on the operator's server, so no
third party holds keys or money. Every movement lands in an append-only ledger
that is checked against what the chain holds, and operators work in a console
with roles, mandatory two-factor sign-in and an audit log.

![The console's Home: what is in custody, what needs a person, and each network](application/frontend/admin-app/screenshots/home.png)

![A confirmed payout's page in the console](application/frontend/admin-app/screenshots/payout.png)

![The console's networks page](application/frontend/admin-app/screenshots/networks.png)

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
container, on one volume. No release image is published yet, so build it from
this checkout first, as [Build the image](#build-the-image) says.

1. Write `fiatless.env`, one `NAME=value` a line with bare values: a fresh
   testnet-only seed in `ETHEREUM_WALLET_MNEMONIC` and a Sepolia node in
   `ETHEREUM_NODE_URL`.
2. Run the image:

   ```sh
   docker run -d --name fiatless --user 0 --restart unless-stopped --stop-timeout 60 \
     --log-driver local --log-opt max-size=20m --log-opt max-file=5 \
     -p 127.0.0.1:3500:3500 -p 127.0.0.1:8080:8080 \
     -v fiatless-data:/var/lib/fiatless --env-file fiatless.env fiatless
   ```

3. Read the first console password, printed once, and sign in at
   http://127.0.0.1:3500/admin/:

   ```sh
   docker logs fiatless
   ```

That password signs in once, to set your own; the sign-in with your own one
then sets up an authenticator app. The API answers on http://127.0.0.1:8080.
Both listen on loopback only. The image generates the database passwords, the
webhook signing key and the console's keys on its volume and never prints them.

Mainnet runs the same steps with `MODE=mainnet` and mainnet nodes.
[Deploy](application/frontend/docs-site/operate/install/deploy.md#one-image)
says what each option is for, and how to run real money: the production
composition with your own PostgreSQL, or the one image on a host nobody else
uses, after the [launch checklist](application/frontend/docs-site/operate/install/launch-checklist.md).

Then follow the [API quickstart](application/frontend/docs-site/quickstart.md):
create an address, take a payment, send a payout.

### Build the image

`fiatless` in the steps above is the image this builds from the checkout:

```sh
docker build --target omnibus --file application/deploy/Dockerfile --tag fiatless .
```

## Documentation

- [The docs site](https://fiatless.devforth.io/): the API guides and
  reference, the webhook events, and the operator docs. Its source is
  [application/frontend/docs-site](application/frontend/docs-site/index.md).
- [Held payments](application/frontend/docs-site/held-payments.md): check a
  payment before its money moves.
- [Operator docs](application/frontend/docs-site/operate/index.md): install,
  connect, run and respond, with the
  [alerts](application/frontend/docs-site/operate/alerts/index.md) and
  [backups and recovery](application/frontend/docs-site/operate/run/backups-and-recovery.md).
- [Architecture](application/frontend/docs-site/operate/architecture/index.md):
  how money moves through an install, why the money rules live in PostgreSQL,
  the glossary, and the [known debts and roadmap](application/frontend/docs-site/operate/architecture/known-debts.md).
- [`.env.example`](.env.example): every setting.

## Repository

| Path | What |
|---|---|
| `application/backend` | Go API, chain scanners, payout and sweep lanes, CLI and migrations |
| `application/frontend/admin-app` | The operator console (AdminForth) |
| `application/frontend/docs-site` | The docs site (VitePress) |
| `application/deploy` | The Dockerfile of the one image, the compose files and the alert rules |

[ARCHITECTURE.md](ARCHITECTURE.md) maps the code, and
[CONTRIBUTING.md](CONTRIBUTING.md) says how to build, test and change it.

## Security and license

- Report a vulnerability privately, as [SECURITY.md](.github/SECURITY.md) says.
- [MIT](LICENSE), Copyright (c) Devforth.io. [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)
  names the parts that come from other projects under their own licences.
