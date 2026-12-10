---
title: "Tron"
---

# Tron

The Tron node Fiatless reads, the plans that carry it, and Tronscan. What Fiatless believes of a node is under
[Nodes](nodes.md#trust-model).

For the Nile test network a seed is enough: the default node, TronGrid's public Nile endpoint, serves it.

## What the node must answer {#node-requirements}

Fiatless speaks gRPC to java-tron, its Wallet and WalletSolidity services.

| The node | Without it |
|---|---|
| Runs with `vm.supportConstant = true` | Tron is left out at start, naming the flag |
| Runs with `vm.saveInternalTx = true`, set before it processes the blocks you will scan | TRX that a contract sends a customer is not credited; it shows as [DepositGapsOpen](../alerts/deposits.md#depositgapsopen). No API reports this flag: check the node's `config.conf` |
| Runs with `storage.balance.history.lookup = true` | The treasury's TRX balance is checked by two agreeing reads instead of one |
| Allows enough credits a second and a day | Tron is read cheaply: see [Small plans](#small-plans) |

| Setting | Default |
|---|---|
| `TRON_NODE_ADDRESS`, a gRPC `host:port` | `grpc.trongrid.io:443` on mainnet, `grpc.nile.trongrid.io:50051` on Nile |
| `TRON_NODE_TLS` | On for a public mainnet host, off otherwise |
| `TRON_API_KEY` | None. Refused without TLS |
| `TRON_API_KEY_HEADER` | `TRON-PRO-API-KEY`, TronGrid's |
| `TRON_SOLIDITY_NODE_ADDRESS` | The node's own address with TLS, its port 50061 without. Set it if your node serves WalletSolidity elsewhere |
| `TRON_RPS` | 10 |

## TronGrid credits {#trongrid-credits}

TronGrid counts credits, not requests. Following mainnet takes about 33,000,000 credits a day and at least 1,000 a second.
Read both limits of your account in the TronGrid dashboard (these were read on 2026-12-03):

| Account | A day | A second | Follows mainnet |
|---|---|---|---|
| A new free account | 3,000,000 | 500 | Cheaply |
| An older Basic (VIP) account | 90,000,000 | 13,500 | Yes |
| No key | — | 300 | Cheaply, deposits only |

The limits are the account's, shared by all its keys. Past the second's limit TronGrid refuses every call of the account
for 30 seconds, payouts included. Nile is not counted this way.

## Providers {#providers}

| Option | About a month |
|---|---|
| Your own java-tron node, with the three flags above | The server: 16 cores, 32 GB of RAM and a 3.5 TB SSD |
| TronGrid, an account whose limits cover the numbers above | By TronGrid's quote |
| [Chainstack](https://chainstack.com/pricing/), Growth plan or higher. Not tried by us: ask whether its nodes run with `vm.saveInternalTx` | $49 (read on 2026-12-04) |

Your own node on your own network:

```sh
TRON_NODE_ADDRESS=10.0.0.5:50051
```

TronGrid with a key. For another provider, change the host and set `TRON_API_KEY_HEADER` to the header it reads, such as
`x-token`:

```sh
TRON_NODE_ADDRESS=grpc.trongrid.io:443
TRON_NODE_TLS=true
TRON_API_KEY_FILE=/run/secrets/fiatless_api/tron-api-key
```

## Small plans {#small-plans}

Fiatless reads Tron in full or cheaply, and picks the way your plan allows. There is no setting. It asks once at start,
and when you press **Check again** on the Tron network page.

| | Full reads | Cheap reads |
|---|---|---|
| A deposit shows | Within 3 seconds | Up to a minute later |
| TRX a contract sends a customer | Credited | Not seen. The balance check reports it as a [deposit gap](../alerts/deposits.md#depositgapsopen), which you credit from the console |
| Credits a day | About 33,000,000 | Under 2,500,000, plus payouts and sweeps |
| Fits | Your own node, or an account with 1,000 credits a second | A free TronGrid account. Without a key: deposits only, and no balance check |

In cheap mode Home and the Tron network page show one warning.

**What a free account holds:** about 10,000 transactions a day at your addresses, each costing 80 credits, dust included.
Past that, deposits show later and the scanner may fall behind for good. Move to a bigger plan before you get near it.

**Run one api replica** on a small plan. Two on one account pass the limit together, and TronGrid then refuses payouts
too.

Cheap reads take token transfers from the node's JSON-RPC, `TRON_NODE_HTTP_URL`. Fiatless derives it for TronGrid. For
another provider on a small plan, set it, or Tron is left out.

To read in full again, move to a bigger plan, set its key, and press **Check again** or create the api's container again.

### Catching up on a free plan {#catching-up-on-a-free-plan}

After a restart or an outage the scanner catches up by itself, and payouts and sweeps wait until it has. On a free plan
this takes about 6 to 8 hours from 2,000 blocks behind (100 minutes), and about two days after a 12-hour outage. At the
daily volume above it may never catch up: then only a bigger plan helps.

### A block cheap reads cannot read {#logs-behind-or-too-many}

Tron waits and skips nothing in these cases. `/readyz` names the wait.

| Wait | What to do |
|---|---|
| `tron_node_logs_behind` | The JSON-RPC node is behind the gRPC node. It ends by itself |
| `tron_node_logs_unmatched` | The two nodes are on different chains, or the JSON-RPC node refuses `eth_getBlockByNumber`. Correct `TRON_NODE_HTTP_URL` |
| `tron_node_logs_too_many` | One block holds more than 10,000 transfers of your tokens. Only a plan or node that allows full reads passes it |

## Tronscan {#tronscan}

Fiatless asks Tronscan, a second source, two things: the treasury's history, and whether an expired payout really is
absent before it signs it again. While Tronscan does not answer, Tron deposits are credited but not swept, and such a
payout waits.

**When Tronscan shows a payout that your node does not, it may have been paid.** Fiatless then does not sign it again,
and the api's log warns with `held by Tronscan`. Look it up on an explorer and check that your node serves full blocks.
Do not fail it or pay it again.

```sh
TRONSCAN_BASE_URL=https://apilist.tronscanapi.com
TRONSCAN_API_KEY_FILE=/run/secrets/fiatless_api/tronscan-api-key
```

On mainnet its API needs a key. On Nile the defaults work without one. A wrong URL fails the treasury's history as
`history_tron_tronscan_misconfigured`: correct it, create the api's container again, then press **Retry** on the
network's page in the console.
