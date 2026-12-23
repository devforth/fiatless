---
title: "Wallets"
---

# Wallets

## List customer addresses {#listwallets}

`listWallets` · `GET /api/v1/wallets` · scope `ledger:read`

Filter by `external_id` and `network` to find one customer's address,
or by `address` to find whose address it is.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `external_id` | string | Optional. |
| `address` | string | Optional. A customer address as `createWallet` answered it. On an EVM network any case matches. |
| `network` | string | Optional. A network's `code`, in any case, or its `id`, from `listNetworks`. A code names the network this install runs for it, so the same code works on a testnet install and a mainnet one. One that names no network of this install answers `400` with `error.field`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of customer addresses. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | [Wallet](wallets.md#getwallet)[] |  |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "fc47a48f-088e-58e7-aaac-ba6b388082a8",
      "external_id": "8842",
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "network": "ethereum",
      "address": "0x6Fac4D18c912343BF86fa7049364Dd4E424Ab9C0",
      "assets": [
        "eth"
      ],
      "created_at": "2026-12-09T07:41:51.691947Z"
    },
    {
      "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
      "external_id": "8842",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "network": "bitcoin",
      "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
      "assets": [
        "btc"
      ],
      "created_at": "2026-12-09T07:41:51.588304Z"
    }
  ],
  "next_cursor": null
}
```

## Create customer address {#createwallet}

`createWallet` · `POST /api/v1/wallets` · scope `wallets:write`

Creates the address for one customer on one network and answers it in
the same call.

Only the assets in `assets` are credited to the address. Leave `assets`
out and the address accepts every asset the network takes deposits in,
one the operator turns on later too.

The network and `external_id` make a retry safe at any age: a repeat
with the same `assets`, or again without them, creates nothing and
answers `200` with the address as it is now and `Idempotent-Replayed`.
A repeat with other `assets` answers `409` with `resource_conflict`,
naming the address. A halted network issues no new address and answers
`409` with `network_halted`. A network this install does not run now
answers `503`, as does the call while the operator recovers the
install's database after a restore. Keys and seeds are never returned.

<p class="fl-label">Headers</p>

| Name | Type | Note |
|---|---|---|
| `Idempotency-Key` | string | Optional. Optional: the network and `external_id` already make a retry safe at any age. A key is unique among this call's keys: `createWallet` and `createPayout` keep separate keys, so the same text sent to each is two keys. The same key with the same body returns the first response. With another body it answers `409` with `idempotency_key_conflict`. The install keeps a key for 24 hours; after that it is free again. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `network` | string | Required. The network's `code`, in any case, or its `id`, from `listNetworks`. A code is the network this install runs for it; one that names none answers `400` with `error.field`, an unknown `id` `404`. The address's `network_id` is the network's `id` either way, and a replay may name the network either way. |
| `external_id` | string | Required. Your reference for the customer, unique per network. Control, format (such as bidirectional or zero-width), line separator and replacement (U+FFFD) characters are refused. |
| `assets` | string[] | Optional. The assets this address accepts; only these are credited. Each is an asset's `code` on this network, in any case, or its `id`, from `listAssets`, and must have `capabilities.deposit` set. A code that names none of the network's assets answers `400` naming the codes the network takes deposits in, one two assets share `400` naming their ids. Leave it out for every asset the network takes deposits in, one turned on later too. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
  --json @- <<JSON
{
  "network": "bitcoin",
  "external_id": "$EXTERNAL_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The address the network's `external_id` already names, for the same `assets`. Headers: `Location`, `Idempotent-Replayed`. |
| `201` | The address, or a replay of the same key and body. Headers: `Location`, `Idempotent-Replayed`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `422` | The asset cannot be used for this call, the amount has more precision than the asset, or a Bitcoin payout is below its destination's dust limit. The codes are `asset_unavailable`, `invalid_amount_precision` and `amount_below_dust_limit`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The network's node did not answer, or what the call reads is unavailable; try again later. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `external_id` | string |  |
| `network_id` | uuid |  |
| `network` | string | The network's `code`, such as `tron`. |
| `address` | string | The customer's address; its type is the network's `address_type`. |
| `assets` | string[] | The `code` of each asset the address accepts now, sorted: those it was created for and any an operator accepted there since, or, when created without `assets`, every asset the network takes deposits in. Two assets of one network can share a code. |
| `created_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": [
    "btc"
  ],
  "created_at": "2026-12-09T07:41:51.588304Z"
}
```

## Get customer address {#getwallet}

`getWallet` · `GET /api/v1/wallets/{id}` · scope `ledger:read`

Reads an address `createWallet` answered.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets/$WALLET_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The customer address as it is now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `external_id` | string |  |
| `network_id` | uuid |  |
| `network` | string | The network's `code`, such as `tron`. |
| `address` | string | The customer's address; its type is the network's `address_type`. |
| `assets` | string[] | The `code` of each asset the address accepts now, sorted: those it was created for and any an operator accepted there since, or, when created without `assets`, every asset the network takes deposits in. Two assets of one network can share a code. |
| `created_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": [
    "btc"
  ],
  "created_at": "2026-12-09T07:41:51.588304Z"
}
```
