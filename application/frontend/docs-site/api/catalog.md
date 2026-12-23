---
title: "Catalog"
---

# Catalog

## List networks {#listnetworks}

`listNetworks` · `GET /api/v1/networks` · scope `ledger:read`

Returns every network your install has turned on, EVM networks the
operator added included. Each one carries the confirmations a payment
needs. Every request that takes a network takes its `code` or its `id`.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of networks. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | object[] |  |
| `data[].id` | uuid |  |
| `data[].code` | string | What every request that takes a network takes in place of its `id`: `tron`, `ethereum`, `bsc`, `bitcoin`, `solana`, `xrpl`, or `evm-<chain id>` for an EVM network the operator added. An install runs one network of each code, so the code is the same on a testnet install and a mainnet one. |
| `data[].family` | enum | The family whose rules the network follows: its address format, its tokens, and what a payout's `destination` may carry, such as a `tag` on `xrpl` and a `wallet_owner` for a token on `solana`. One of `evm`, `tron`, `bitcoin`, `solana`, `xrpl`. |
| `data[].name` | string | The network's name for people, a test network's own name included. |
| `data[].native_symbol` | string | The symbol of the coin the network's fees are paid in. |
| `data[].testnet` | boolean | True on a test network, whose coins have no value. |
| `data[].explorer_tx_url` | string or null | A transaction's page on a block explorer, `{tx_hash}` standing for the transaction's `tx_hash`; null when the operator set none. |
| `data[].confirmations` | object |  |
| `data[].confirmations.required` | integer | The blocks that must include or follow a payment before it is confirmed and credited; a transaction's `confirmations.required`. |
| `data[].address_type` | enum | The type of every customer address this install issues on the network: on Bitcoin the install's one type, `p2tr` by default. One of `bech32`, `p2tr`, `evm_hex`, `tron_base58check`, `solana_base58`, `xrpl_classic`. |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "code": "bitcoin",
      "family": "bitcoin",
      "name": "Bitcoin Signet",
      "native_symbol": "BTC",
      "testnet": true,
      "explorer_tx_url": "https://mempool.space/signet/tx/{tx_hash}",
      "confirmations": {
        "required": 6
      },
      "address_type": "p2tr"
    },
    {
      "id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "code": "ethereum",
      "family": "evm",
      "name": "Ethereum Sepolia",
      "native_symbol": "ETH",
      "testnet": true,
      "explorer_tx_url": "https://sepolia.etherscan.io/tx/{tx_hash}",
      "confirmations": {
        "required": 12
      },
      "address_type": "evm_hex"
    }
  ],
  "next_cursor": null
}
```

## List assets {#listassets}

`listAssets` · `GET /api/v1/assets` · scope `ledger:read`

Lists the assets you can use: every asset belongs to one network, and
one the operator has not enabled yet is not listed. `code=usdt&network=tron`
finds USDT on TRON.

A capability is `true` only while the install runs that workflow for
the asset.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `network` | string | Optional. A network's `code`, in any case, or its `id`, from `listNetworks`. A code names the network this install runs for it, so the same code works on a testnet install and a mainnet one. One that names no network of this install answers `400` with `error.field`. |
| `code` | string | Optional. A coin's `code`, in any case. One network can list two assets of one code, such as a token and its bridged copy. A code no coin of this install has answers `400` with `error.field`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/assets" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of assets. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | object[] |  |
| `data[].id` | uuid | The asset's identity; two assets of one network can share a `code`. |
| `data[].code` | string | The coin's code, the same on every network that carries it, and the code `listRates` keys its rate by. Requests compare it without regard to case. |
| `data[].network` | string | The `code` of the asset's network. |
| `data[].network_id` | uuid |  |
| `data[].standard` | enum | One of `native`, `evm_erc20`, `tron_trc20`, `solana_spl`, `xrpl_issued`. |
| `data[].symbol` | string |  |
| `data[].name` | string |  |
| `data[].logo_url` | string or null | A path on the install's own origin, such as `/static/btc.svg`; null when the coin has no logo. |
| `data[].decimals` | integer or null | The decimal places an amount of the asset may have. Null only for an XRPL issued currency, whose amounts are decimals of their own. |
| `data[].onchain_identity` | any or null | Null for a network's native coin. |
| `data[].capabilities` | object | What the asset can be used for now, on this install. |
| `data[].capabilities.deposit` | boolean | A payment of it to a customer address is credited. |
| `data[].capabilities.payout` | boolean | A payout can send it. |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
      "code": "usdt",
      "network": "ethereum",
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "standard": "evm_erc20",
      "decimals": 6,
      "onchain_identity": {
        "contract_address": "0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0"
      },
      "name": "Tether USD",
      "symbol": "USDT",
      "logo_url": "/static/usdt.svg",
      "capabilities": {
        "deposit": true,
        "payout": true
      }
    },
    {
      "id": "e6af77d7-aabc-5c3f-93c2-6fd13ea974c8",
      "code": "eth",
      "network": "ethereum",
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "standard": "native",
      "decimals": 18,
      "onchain_identity": null,
      "name": "Ethereum",
      "symbol": "ETH",
      "logo_url": "/static/eth.svg",
      "capabilities": {
        "deposit": true,
        "payout": true
      }
    },
    {
      "id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "code": "btc",
      "network": "bitcoin",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "standard": "native",
      "decimals": 8,
      "onchain_identity": null,
      "name": "Bitcoin",
      "symbol": "BTC",
      "logo_url": "/static/btc.svg",
      "capabilities": {
        "deposit": true,
        "payout": true
      }
    }
  ],
  "next_cursor": null
}
```

## List USD rates {#listrates}

`listRates` · `GET /api/v1/rates` · scope `ledger:read`

Returns the stored USD rate of each coin that has an asset on a network
this install runs. This call never asks a provider. An asset's `code`
from `listAssets` is its coin's code here; a symbol alone does not say
which coin it is.

Without `codes`, every such coin is listed, including coins with no
rate. `codes` takes up to 100 codes, comma-separated, compared without
regard to case. An empty or unknown code, a code repeated in any case, a
repeated parameter or an unknown parameter is refused.

A missing, stale or disputed rate has a `null` price. A `degraded` price
comes from one source. A rate is a reference, never a quote: it changes
no balance and no payout.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `codes` | string[] | Optional. Coin codes, comma-separated, in any case; omit it for every coin this install quotes. |

```sh
curl -sS "$FIATLESS_URL/api/v1/rates" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | USD rates. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | Stored rates could not be read. The code is `rates_unavailable`. A coin with no fresh rate is not this error: it comes back in a `200`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | object[] |  |
| `data[].code` | string | A coin code as stored. A request may send it in any case. At most 128 UTF-8 bytes, with no whitespace, control characters or commas. |
| `data[].price_usd` | string or null | Positive exact decimal string for fresh or degraded rates. Null for disputed, stale or unavailable rates; never synthesized as zero. |
| `data[].status` | enum | fresh: at least two recent timestamped providers agree within policy. degraded: a single recent source. disputed: recent timestamped sources disagree beyond policy. stale: observations exist but have expired. unavailable: no valid observation. Quality and expiry are evaluated on every read. One of `fresh`, `degraded`, `disputed`, `stale`, `unavailable`. |
| `data[].as_of` | date-time or null | Oldest contributing source timestamp; null for an untimed display price or no price. |
| `data[].expires_at` | date-time or null | When the oldest contributing observation expires under the install's rate policy. Null when there is no usable price. Averaging observations never renews their age. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "code": "btc",
      "price_usd": "97015.2",
      "status": "fresh",
      "as_of": "2026-12-09T07:41:31.432012Z",
      "expires_at": "2026-12-09T07:46:31.432012Z"
    },
    {
      "code": "eth",
      "price_usd": "3601.055",
      "status": "fresh",
      "as_of": "2026-12-09T07:41:31.432012Z",
      "expires_at": "2026-12-09T07:46:31.432012Z"
    },
    {
      "code": "usdt",
      "price_usd": "1.00005",
      "status": "fresh",
      "as_of": "2026-12-09T07:41:31.432012Z",
      "expires_at": "2026-12-09T07:46:31.432012Z"
    }
  ]
}
```

## List coins {#listcoins}

`listCoins` · `GET /api/v1/coins` · scope `ledger:read`

Every coin the install knows. An asset's `code` from `listAssets` is
its coin's code. A coin is quoted when it has rate sources; there is
no other switch. The call takes no query parameters.

```sh
curl -sS "$FIATLESS_URL/api/v1/coins" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The coins. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | object[] |  |
| `data[].id` | uuid |  |
| `data[].code` | string |  |
| `data[].name` | string |  |
| `data[].symbol` | string |  |
| `data[].logo_url` | string or null | A path on the install's own origin, such as `/static/btc.svg`; null when the coin has no logo. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "2c7370f6-0db2-5930-9fb5-9f5490a8bf82",
      "code": "trx",
      "name": "TRON",
      "symbol": "TRX",
      "logo_url": "/static/trx.svg"
    },
    {
      "id": "88364724-5ad8-55af-8b20-b32f2a09c820",
      "code": "eth",
      "name": "Ethereum",
      "symbol": "ETH",
      "logo_url": "/static/eth.svg"
    },
    {
      "id": "142a4958-ac77-58d2-b4f3-268f13fa3abf",
      "code": "bnb",
      "name": "BNB",
      "symbol": "BNB",
      "logo_url": "/static/bnb.svg"
    },
    {
      "id": "d98a87b3-39c5-5d08-9340-032cc013bd6f",
      "code": "btc",
      "name": "Bitcoin",
      "symbol": "BTC",
      "logo_url": "/static/btc.svg"
    },
    {
      "id": "1444f4b3-9256-5cce-ae34-d48715169e0c",
      "code": "sol",
      "name": "Solana",
      "symbol": "SOL",
      "logo_url": "/static/sol.svg"
    },
    {
      "id": "22466cad-c4f8-5b8a-a84d-78ee9bce7800",
      "code": "xrp",
      "name": "XRP",
      "symbol": "XRP",
      "logo_url": "/static/xrp.svg"
    },
    {
      "id": "c8bedab4-d38a-5b49-b74d-650853bc9597",
      "code": "usdt",
      "name": "Tether USD",
      "symbol": "USDT",
      "logo_url": "/static/usdt.svg"
    },
    {
      "id": "caebcb6b-a85a-54e7-a533-95a09b874e04",
      "code": "usdc",
      "name": "USD Coin",
      "symbol": "USDC",
      "logo_url": "/static/usdc.svg"
    }
  ]
}
```
