---
title: "Wallets"
---

# Wallets

## List customer addresses {#listWallets}

`listWallets` · `GET /api/v1/wallets` · scope `ledger:read`

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `page.next_cursor`. |
| `status` | enum | Optional. One of `queued`, `allocating`, `active`, `failed`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of addresses. |
| `401` | Missing or invalid Bearer credential. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | [Wallet](/api/wallets#getWallet)[] |  |
| `page` | object |  |
| `page.next_cursor` | string or null |  |
| `page.has_more` | boolean |  |

## Create customer address {#createWallet}

`createWallet` · `POST /api/v1/wallets` · scope `wallets:write`

Queues a new address. It is ready after `wallet.activated`; a
&lt;placeholder> outside code stays text.

<p class="fl-label">Headers</p>

| Name | Type | Note |
|---|---|---|
| `Idempotency-Key` | string | Required. Unique per POST. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. |
| `external_id` | string | Required. Customer reference, unique per network. |
| `asset_ids` | uuid[] | Required. |
| `address_type` | enum or null | Optional. One of `p2tr`, `evm_hex`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
  --json @- <<JSON
{
  "network_id": "$NETWORK_ID",
  "external_id": "$EXTERNAL_ID",
  "asset_ids": [
    "$ASSET_ID"
  ]
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `202` | Address queued. Headers: `Location`. |
| `409` | Incompatible state \| the code is `resource_conflict`. |

<p class="fl-label">202 Accepted</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `external_id` | string |  |
| `status` | enum | One of `queued`, `allocating`, `active`, `failed`. |
| `address` | string or null | Null until active. |
| `failure` | object or null |  |
| `failure.code` | string |  |
| `failure.retryable` | boolean |  |

<p class="fl-caption">Example · 202 Accepted</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "status": "queued",
  "address": null,
  "failure": null
}
```

## Get customer address {#getWallet}

`getWallet` · `GET /api/v1/wallets/{id}` · scope `ledger:read`

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. |

```sh
curl -sS "$FIATLESS_URL/api/v1/wallets/$WALLET_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | Current state. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `external_id` | string |  |
| `status` | enum | One of `queued`, `allocating`, `active`, `failed`. |
| `address` | string or null | Null until active. |
| `failure` | object or null |  |
| `failure.code` | string |  |
| `failure.retryable` | boolean |  |
