---
title: "HTTP API"
---

# HTTP API

The calls behind the operator console.

| Operation | Request | Scope |
|---|---|---|
| [`failPayout`](#failpayout) | `POST /api/v1/admin/withdrawals/{id}/fail` | `admin:chains` |
| [`listCoins`](#listcoins) | `GET /api/v1/coins` | `ledger:read` |
| [`getMetrics`](#getmetrics) | `GET /api/v1/metrics` | `admin:metrics` |

## Withdrawals

Payouts only a person can end.

### Fail a payout {#failpayout}

`failPayout` · `POST /api/v1/admin/withdrawals/{id}/fail` · scope `admin:chains`

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. Why it can never be paid. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/withdrawals/$WITHDRAWAL_ID/fail" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{
  "reason": "$REASON"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The payout failed. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `status` | enum | One of `failed`. |

### List coins {#listcoins}

`listCoins` · `GET /api/v1/coins` · scope `ledger:read` · testnet only

```sh
curl -sS "$FIATLESS_URL/api/v1/coins" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The coins. |

## Operations

### Get metrics {#getmetrics}

`getMetrics` · `GET /api/v1/metrics` · scope `admin:metrics`

```sh
curl -sS "$FIATLESS_URL/api/v1/metrics" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The Prometheus text. |
