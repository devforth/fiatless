---
title: "Bitcoin, Solana and XRPL"
external: [online_delete]
---

# Bitcoin, Solana and XRPL

What each node must answer, which plans do, and the lines to set. These networks take deposits, pay out and sweep, but
their payouts and sweeps have not been run on mainnet yet: start with small amounts. What Fiatless believes of a node
is under [Nodes](nodes.md#trust-model).

Prices were read in November and December 2026 from each vendor's own page. We have not bought these plans: check a node
as shown below before you rely on it.

## Bitcoin {#bitcoin}

| Fiatless needs | Without it |
|---|---|
| Bitcoin Core 25.0 or later, with an RPC user and password | Bitcoin is left out at start, naming the version found |
| A node that is not pruned, or is pruned only below the block the scan resumes from | Bitcoin is left out, naming the pruned height |
| An Esplora index of the same network. It names the blocks that touched an address and gives address balances | Bitcoin is left out, naming the setting |

No `txindex` is needed. Core speaks plain HTTP, so on mainnet name it by a private IP address or put TLS in front of it
([Transport](nodes.md#transport)).

```sh
BITCOIN_NODE_URL=http://10.0.0.6:8332
BITCOIN_NODE_USER=fiatless
BITCOIN_NODE_PASSWORD_FILE=/run/secrets/fiatless_api/bitcoin-node-password
BITCOIN_HISTORY_INDEX_URL=https://<your Esplora>/api
BITCOIN_WALLET_ADDRESS_TYPE=p2tr
```

**Choose the address type before the first start.** `BITCOIN_WALLET_ADDRESS_TYPE` is `p2tr` (the default) or `p2wpkh`,
and it decides the treasury. Changed later, it halts Bitcoin: deposits are still credited, but no address is issued and
nothing is paid or swept until you set the old type again.

| Option | About a month |
|---|---|
| Your own Bitcoin Core and your own Esplora ([electrs](https://github.com/Blockstream/electrs)). Nobody else sees your addresses | The server: over 750 GB of disk for Core, and more than 600 GB for electrs |
| A hosted Esplora, such as [mempool.space](https://mempool.space/docs/api/rest), beside your own Core | Free and rate-limited: past its limits it answers 429. It sees every customer address |
| A hosted Bitcoin RPC, such as [Chainstack's](https://chainstack.com/pricing/) | $49, if its nodes answer `getblock` at verbosity 3 |

To check a node, `bitcoin-cli getnetworkinfo` must report a `version` of 250000 or more, and
`bitcoin-cli getblockchaininfo` must report `"pruned": false`.

## Solana {#solana}

Solana support is early and has known issues. It has not been tested against a production mainnet node.

| Fiatless needs | Without it |
|---|---|
| `SOLANA_NODE_URL`: there is no default node | Solana is left out, naming the setting |
| `getBlocks` over a 64-slot span | Solana is left out. Some free plans allow 5 slots only |
| `getBlock` at `finalized` with transaction version 1 and `transactionDetails` `accounts` | The scanner waits on the block |
| `getSignaturesForAddress`, which shows whether a new customer address was used before | The address is not swept automatically |

```sh
SOLANA_NODE_URL_FILE=/run/secrets/fiatless_api/solana-node-url
SOLANA_RPS=5.8
```

Check a node before you buy or switch. Put its URL in a file only you can read. The script prints the host, never the
key, and reports a refusal for rate as inconclusive:

```sh
SOLANA_NODE_URL_FILE=<that file> scripts/nodes/verify-solana-node.sh - mainnet
```

The scanner makes about 9 million calls a month. The largest block Solana allows is several gigabytes of JSON, so give
the Fiatless host four free cores and a 1 Gbit/s link to the node.

| Option | About a month |
|---|---|
| Your own [Agave RPC node](https://docs.anza.xyz/operations/requirements) | The server: 16 cores, 512 GB of RAM and 2.5 TB of NVMe disk |
| [Chainstack](https://chainstack.com/pricing/), Growth plan or higher | $49 for 20 million request units |
| [Helius](https://www.helius.dev/pricing) | $49 for 10 million credits, about what the scanner needs |
| [Alchemy](https://www.alchemy.com/pricing), pay as you go | About $155 |

Solana's public endpoint is for a test network only.

### When the cluster is congested {#solana-congestion}

Payouts and sweeps pay the base fee, 5,000 lamports a signature, with no priority fee. On a congested cluster a send can
expire without being included. After 10 expired tries, about 15 minutes, the payout fails as `attempts_exhausted`,
with nothing paid, and the merchant creates it again. A sweep is planned again by itself.

## XRPL {#xrpl}

Fiatless handles XRP only, no issued tokens.

| Fiatless needs | Without it |
|---|---|
| rippled 1.11 or later whose `rippled.cfg` sets `[network_id]` (`main` or `testnet`) | XRPL is left out, naming `[network_id]` |
| Validated ledgers back past your longest outage. Keep `online_delete` at 20,000 ledgers, about a day, or more | The scanner waits until a node serves them |
| `account_info` and `account_tx` | A new customer address is not swept automatically |
| `simulate` (rippled 2.4 or later), the dry run of each payout | A payout the ledger fails still pays its fee |

```sh
XRPL_NODE_URL_FILE=/run/secrets/fiatless_api/xrpl-node-url
XRPL_RPS=10
```

| Option | About a month |
|---|---|
| Your own [rippled](https://xrpl.org/docs/infrastructure/installation/system-requirements) | The server: 8 cores, 64 GB of RAM and an SSD that sustains 10,000 IOPS |
| [Chainstack](https://chainstack.com/pricing/), Growth plan or higher | $49 for 20 million request units; Fiatless makes about 1.5 million calls |

Public servers such as `s.altnet.rippletest.net` are for a test network only.

To check a node, `server_info` must name your network's `network_id` (0 on mainnet, 1 on testnet), and its
`complete_ledgers` must cover the ledgers you need.
