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
| Serves enough credits or calls a day and a second | Every block costs one `GetTransactionInfoByBlockNum` | Tron reads cheaply, with a warning: see [TronGrid credits](#trongrid-credits) and [Small plans](#small-plans). |

| Setting | Default | Notes |
|---|---|---|
| `TRON_NODE_ADDRESS` | `grpc.trongrid.io:443` on mainnet, `grpc.nile.trongrid.io:50051` on Nile | gRPC `host:port`. Set it on mainnet: the default is TronGrid without a key, which cannot follow mainnet. |
| `TRON_NODE_TLS` | TLS for a public host on mainnet, plaintext otherwise | `true` for any public host. A public mainnet host without TLS is refused. |
| `TRON_API_KEY` | none | Sent on every call. Refused over a channel without TLS, on every network. |
| `TRON_API_KEY_HEADER` | `TRON-PRO-API-KEY`, TronGrid's | The gRPC header your provider reads the key from, such as `x-token`. A name gRPC cannot carry leaves Tron out, naming the setting. |
| `TRON_SOLIDITY_NODE_ADDRESS` | Derived | Under TLS the node's own address, as on TronGrid's 443; in plaintext port 50052 on `grpc.trongrid.io` and 50061, java-tron's own, elsewhere. Set it if your node serves WalletSolidity anywhere else. |
| `TRON_RPS` | 10 | Calls a second to the node, and as many again to WalletSolidity, per replica. |
| `TRON_NODE_HTTP_URL` | `https://api.trongrid.io/jsonrpc` for TronGrid's mainnet host, `https://nile.trongrid.io/jsonrpc` for Nile's, none for any other node | The node's JSON-RPC URL, which [cheap reads](#small-plans) take token transfers from. `https://` whenever `TRON_API_KEY` is set. |

## TronGrid credits {#trongrid-credits}

Since its v1.12.0 (announced on 2026-11-23, [changelog](https://www.trongrid.io/changeLog/v1-12-0)) TronGrid meters
credits, not requests, and a method's cost is on its [credit costs page](https://www.trongrid.io/creditCosts).
`GetTransactionInfoByBlockNum`, which Fiatless calls for every block, costs 1,000 credits, and `GetBlockByNum2` 80
(read on 2026-12-03). A block comes every 3 seconds, 28,800 a day, so following mainnet costs about 31 million credits
a day, and Fiatless needs about 33 million with its head reads, payouts and custody reads.

Judge an account by its two limits, not its price: both are in the TronGrid dashboard.

| Account | A day | A second | Follows mainnet |
|---|---|---|---|
| A new free account | 3,000,000 | 500 | Cheaply: a second's limit is below one block's 1,000-credit call |
| An older Basic (VIP) account | 90,000,000 | 13,500 | Yes |
| No key | — | 300 | Cheaply, deposits only: mainnet refuses `GetTransactionInfoByBlockNum` without a key every time, over HTTP and gRPC (HTTP 429) |

The limits are the account's, shared by all its keys. A call past the second's limit is refused with HTTP 429, `The
user exceeds the frequency limit(500), and the query server is suspended for 30 s`, and for those 30 seconds every call
of the account is refused, cheaper reads and payout broadcasts included. A spent day's credits are refused until the
daily reset. So read both numbers in the dashboard before you point a mainnet install at TronGrid: Fiatless needs
about 33,000,000 credits a day and at least 1,000 a second, and catching up at the default `TRON_RPS` of 10 spends
about 5,500 a second. A plan below that is read cheaply, see [Small plans](#small-plans). Nile is not metered this way, and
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

## Small plans {#small-plans}

Fiatless reads Tron in one of two ways and picks the one the plan allows; there is no setting. It asks one recent
block's transaction infos at start, and when you press **Check again** on the Tron network page. A plan that serves
them is read in full, as above. A refusal that names a limit below the call's 1,000 credits a second, such as TronGrid's
`The user exceeds the frequency limit(500), and the query server is suspended for 30 s` or, without a key,
`request credit rate exceeded the allowed_credit(300 credits/s), and the query server is suspended for 5 s`, turns
cheap reads on at once, for every replica. A refusal that names no such limit (a burst, a timeout, a node that is down)
changes nothing. Fiatless never asks twice and never on a timer: each refusal stops every call of the account,
payout broadcasts included, for the time it names. Nor does it ask while a Tron payout or sweep is being sent; a
**Check again** pressed meanwhile waits for the send to end. A plan that runs out of its day's credits while read in
full turns cheap reads on as well.

| | Full reads | Cheap reads |
|---|---|---|
| Reads | Every block and every transaction's outcome | Every block in ranges of 10, the transfers of your listed tokens over each range (`eth_getLogs`), and the outcome of each transaction your addresses are party to (`GetTransactionInfoById`) |
| TRX a contract sends a customer address | Credited | Not seen. The balance check reports it as a [deposit gap](../alerts/deposits.md#depositgapsopen), which you credit from the console |
| A deposit shows | At the next block, within 3 seconds | Up to a minute later: the head is read once a range |
| Payouts and sweeps | As always | The same proofs, a few seconds later; they keep a reserve of credits deposits never spend |
| Credits a day at the head | About 33,000,000 | About 1,200,000 plus 80 a transaction of yours, under 2,500,000 for everything but payouts and sweeps |
| Plans that fit | Your own node; a TronGrid account with at least 1,000 credits a second and 33,000,000 a day | A TronGrid free account. Keyless TronGrid reads deposits only: its 300 credits a second hold no payout call and no balance check, so contract-sent TRX is not reported either |
| `/readyz` and the console | Nothing to say | `chains` names `Tron reads in cheap mode`; Home's Needs attention and the Tron network page show one warning |

What cheap reads spend at the head on mainnet, a block every 3 seconds, 2,880 ranges a day:

| Call | Credits | A day |
|---|---|---|
| `GetBlockByLimitNext2`, one a range | 80 | 230,400 |
| `eth_getLogs`, one a range | 255 | 734,400 |
| `GetNowBlock2`, one a range | 80 | 230,400 |
| `GetTransactionInfoById`, one for each transaction of yours: a deposit, a payout, a sweep leg | 80 | by your volume |
| The balance check of each customer address and asset (`GetAccount`, a TRC-20 `balanceOf`), and two head reads a cycle it reads in | counted at 300 and 80 | a new address, a minute later, 15 minutes after it moved, and once a day: 1,000 addresses with 2 assets about 600,000 |

Cheap reads keep within nine tenths of the plan's second over any 1.2 seconds, and pace everything but payouts and
sweeps to 2,500,000 credits a day, so 500,000 of a free plan's 3,000,000 stay for payouts and sweeps. A call that one
second's limit cannot hold, a block's transaction infos or a balance at a block (`getaccountbalance`, 500), is never
sent: the treasury's TRX is read the fallback way. A suspension the node names holds every call until it ends.

Token transfers come over the node's JSON-RPC, `TRON_NODE_HTTP_URL`, which Fiatless derives for TronGrid. With another
provider on a plan that needs cheap reads and no `TRON_NODE_HTTP_URL`, Tron starts in neither mode: start leaves it out,
naming the setting. A logs answer that names a block the gRPC node does not hold, or that stops short of a transfer the
blocks show, is read again, never skipped.

To read in full again, move to a plan or node that serves at least 1,000 credits a second and about 33,000,000 a day,
set its key, and press **Check again** on the Tron network page, or recreate the api. Use one TronGrid account: TronGrid
suspends accounts registered in bulk.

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
