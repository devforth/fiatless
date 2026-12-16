---
title: "HTTP API"
---

# HTTP API

The calls behind the operator console.

Each example reads two exported variables: `FIATLESS_URL`, the api's origin, and `FIATLESS_KEY`, a key holding the call's scope. curl 8.3 or later reads the key by name, so it never shows on a command line.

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
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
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
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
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
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The Prometheus text. |
