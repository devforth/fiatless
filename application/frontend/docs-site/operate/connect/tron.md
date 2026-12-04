---
title: "Tron"
---

# Tron

The Tron node Fiatless reads, the flags it needs, what a plan must allow, and Tronscan. What Fiatless believes of a
node is under [Nodes](nodes.md#trust-model).

## What the node must answer {#node-requirements}

Fiatless speaks gRPC to java-tron: its Wallet service, and its WalletSolidity service for solidified reads. For each
block it reads the block (`GetBlockByNum2`) and every transaction's outcome (`GetTransactionInfoByBlockNum`), and it
reads the head (`GetNowBlock2`) at each 3-second poll.

| The node | Why | Without it |
|---|---|---|
| Runs with `vm.supportConstant = true` | Payout and sweep fee estimates and token reads are constant calls | Tron is left out at start, the flag named. A node that does not answer `GetNodeInfo` composes, and `/readyz` names the flag unconfirmed. |
| Runs with `vm.saveInternalTx = true`, set before it processes the blocks you will scan | TRX a contract sends a customer (a DEX router, a batch payer, a forwarder) shows only in internal transactions | That TRX is never credited; deposit reconciliation raises each one as [DepositGapsOpen](../alerts/deposits.md#depositgapsopen). No API shows the flag: confirm it in the node's `config.conf`. A node or snapshot that processed the blocks without it does not have them. |
| Runs with `storage.balance.history.lookup = true` | The treasury's TRX is read at a solidified block, as an EVM balance is | Custody runs on a fallback, two agreeing reads with no treasury movement between, and the custody task names `tron_trx_custody_fallback` once per start. TronGrid's mainnet keeps no balance history. |
| Serves enough credits or calls a day and a second | Every block costs one `GetTransactionInfoByBlockNum` | See [TronGrid credits](#trongrid-credits) and [Plans below what Fiatless needs](#small-plans). |

| Setting | Default | Notes |
|---|---|---|
| `TRON_NODE_ADDRESS` | `grpc.trongrid.io:443` on mainnet, `grpc.nile.trongrid.io:50051` on Nile | gRPC `host:port`. Set it on mainnet: the default is TronGrid without a key, which cannot follow mainnet. |
| `TRON_NODE_TLS` | TLS for a public host on mainnet, plaintext otherwise | `true` for any public host. A public mainnet host without TLS is refused. |
| `TRON_API_KEY` | none | Sent on every call. Refused over a channel without TLS, on every network. |
| `TRON_API_KEY_HEADER` | `TRON-PRO-API-KEY`, TronGrid's | The gRPC header your provider reads the key from, such as `x-token`. A name gRPC cannot carry leaves Tron out, naming the setting. |
| `TRON_SOLIDITY_NODE_ADDRESS` | Derived | Under TLS the node's own address, as on TronGrid's 443; in plaintext port 50052 on `grpc.trongrid.io` and 50061, java-tron's own, elsewhere. Set it if your node serves WalletSolidity anywhere else. |
| `TRON_RPS` | 10 | Calls a second to the node, and as many again to WalletSolidity, per replica. |

## TronGrid credits {#trongrid-credits}

Since its v1.12.0 (announced on 2026-11-23, [changelog](https://www.trongrid.io/changeLog/v1-12-0)) TronGrid meters
credits, not requests, and a method's cost is on its [credit costs page](https://www.trongrid.io/creditCosts).
`GetTransactionInfoByBlockNum`, which Fiatless calls for every block, costs 1,000 credits, and `GetBlockByNum2` 80
(read on 2026-12-03). A block comes every 3 seconds, 28,800 a day, so following mainnet costs about 31 million credits
a day, and Fiatless needs about 33 million with its head reads, payouts and custody reads.

Judge an account by its two limits, not its price: both are in the TronGrid dashboard.

| Account | A day | A second | Follows mainnet |
|---|---|---|---|
| A new free account | 3,000,000 | 500 | No: a second's limit is below one block's 1,000-credit call |
| An older Basic (VIP) account | 90,000,000 | 13,500 | Yes |
| No key | — | — | No: mainnet refuses `GetTransactionInfoByBlockNum` without a key every time, over HTTP and gRPC (HTTP 429) |

The limits are the account's, shared by all its keys. A call past the second's limit is refused with HTTP 429, `The
user exceeds the frequency limit(500), and the query server is suspended for 30 s`, and for those 30 seconds every call
of the account is refused, cheaper reads and payout broadcasts included. A spent day's credits are refused until the
daily reset. So read both numbers in the dashboard before you point a mainnet install at TronGrid: Fiatless needs
about 33,000,000 credits a day and at least 1,000 a second, and catching up at the default `TRON_RPS` of 10 spends
about 5,500 a second. Never use keyless TronGrid or a new free account for mainnet. Nile is not metered this way, and
keyless Nile TronGrid serves a test install.

### What Fiatless asks a day {#calls-a-day}

To price any plan, per method, at the head on mainnet:

| Method | Calls a day | TronGrid credits a day |
|---|---|---|
| `GetTransactionInfoByBlockNum` | 28,800 | 28,800,000 |
| `GetBlockByNum2` | 28,800 | 2,304,000 |
| `GetNowBlock2` (the head) | about 28,800 | about 2,000,000 |
| Payouts and sweeps: `TriggerConstantContract`, `BroadcastTransaction` | a few per payout or sweep | by your volume |
| Custody and deposit reconciliation: `GetAccountBalance`, constant calls | a few per treasury and customer address and asset | by your addresses |

## Providers {#providers}

| Option | What it serves | About a month | Checked by us |
|---|---|---|---|
| Your own java-tron node, with the three flags above | Everything, with no credit limit | The server: 16 cores, 32 GB of RAM, a 3.5 TB or larger SSD and 100 Mbit/s recommended, 8 cores, 16 GB and 3 TB at the least ([java-tron](https://github.com/tronprotocol/documentation-en/blob/master/docs/using_javatron/installing_javatron.md)). Off your own network, put a TLS terminator that proxies gRPC in front of it. | Nile |
| TronGrid, an account whose limits cover the table above (a Basic (VIP) account, or a plan TronGrid quotes) | Wallet and WalletSolidity over TLS on `grpc.trongrid.io:443`; `vm.supportConstant` true (checked 2026-10-13); no balance history, so TRX custody runs on the fallback | By TronGrid's quote | Nile, keyless |
| Chainstack, Growth plan or higher | Tron gRPC; its docs say Wallet and WalletSolidity on 443, the key in `x-token` | $49 a month for 20 million request units at 250 a second, a Tron call 1 unit: Fiatless's scanner makes about 2.6 million calls a month (read 2026-12-04 from [its pricing](https://chainstack.com/pricing/) and [request units](https://docs.chainstack.com/docs/request-units)). Ask whether its nodes run with `vm.saveInternalTx`. | Not yet |

Your own node on your own network:

```sh
TRON_NODE_ADDRESS=10.0.0.5:50051
```

TronGrid, with a key from an account whose limits cover Fiatless:

```sh
TRON_NODE_ADDRESS=grpc.trongrid.io:443
TRON_NODE_TLS=true
TRON_API_KEY_FILE=/run/secrets/fiatless_api/tron-api-key
```

A provider that reads its key from another header:

```sh
TRON_NODE_ADDRESS=<your provider's Tron gRPC host>:443
TRON_NODE_TLS=true
TRON_API_KEY_HEADER=x-token
TRON_API_KEY_FILE=/run/secrets/fiatless_api/tron-api-key
```

Check a node before you point Fiatless at it, over its HTTP API:
`curl -s -X POST <node-http>/wallet/getnodeinfo | jq .configNodeInfo.supportConstant` prints `true`.

## Plans below what Fiatless needs {#small-plans}

Fiatless reads every Tron block in full. On a node or plan that refuses a block's transaction infos, as TronGrid
answers a key whose limits are too small, the Tron scanner fails on that block every run and skips nothing: Tron's
deposits, payouts and sweeps wait, and `/readyz` names the scanner under `money_lanes` and `tasks`. Move Tron to a
node or plan that serves the calls above, and recreate the api.

## Tronscan {#tronscan}

Tronscan is Tron's second source. Fiatless asks it two things:

- **The treasury's history.** It names the blocks that touched the treasury; the node supplies their contents.
  Without it the treasury's ledger stays partial.
- **Whether an expired payout's send is absent.** A Tron payout whose send expired is signed again only once Tronscan
  has indexed past the block the node's proof stands on and does not know the send. While Tronscan is behind or
  silent, the payout and its holds wait; a send Tronscan holds and the node's blocks do not is logged as a warning and
  left to you, since it may have paid. Sweeps wait the same way.

| Setting | Default | Notes |
|---|---|---|
| `TRONSCAN_BASE_URL` | `https://apilist.tronscanapi.com` on mainnet, `https://nileapi.tronscan.org` on Nile | Tronscan's own API, or your own Tronscan-compatible endpoint: no trailing slash and no `/api`. On mainnet `https://`, or plain `http://` to a private address. |
| `TRONSCAN_API_KEY` | none | Tronscan's mainnet API needs one. |
| `TRONSCAN_RPS` | 5 | Calls a second to Tronscan. |

Start asks it for its genesis block: one that serves another network leaves the treasury's walk out, named on
`/readyz`. A failed read is a warning naming `history_tron_provider_unavailable`, `TRONSCAN_BASE_URL`, its host and
the HTTP status, and `/readyz` does not fail on it. A 404 or a 400 means the URL names no Tronscan API: it spends the
treasury walk's attempts as `history_tron_tronscan_misconfigured`. Fix the URL or the key and recreate the api. A walk
that spent its attempts shows in `fiatless history`, and `fiatless history-resume` with the treasury's wallet id
starts it again.

```sh
TRONSCAN_BASE_URL=https://apilist.tronscanapi.com
TRONSCAN_API_KEY_FILE=/run/secrets/fiatless_api/tronscan-api-key
```
