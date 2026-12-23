---
title: "Balances"
---

# Balances

## List balances {#listbalances}

`listBalances` · `GET /api/v1/balances` · scope `ledger:read`

Returns one balance per asset, for the whole install: on one network,
or on every network this install runs without `network`. Payouts draw
on these balances and leave from your treasury.

There is no balance per customer address: payouts and their fees are
held against the whole install, never one address. To follow one
address, call `listTransactions` with its `wallet_id`.

Every asset a customer address accepts, or the ledger holds, is listed,
with zeroes where nothing moved. Rows sort by `network_id`, then by
`asset_id`; the list is complete, not paged. This call reads only the
ledger, never a node.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `network` | string | Optional. A network's `code`, in any case, or its `id`, from `listNetworks`. One that names no network of this install answers `400` with `error.field`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/balances" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | Every balance on the network, or on every network. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | object[] | Every balance, sorted by `network_id`, then by `asset_id`; not a page. |
| `data[].network_id` | uuid | The network this balance is on. |
| `data[].network` | string | The network's `code`, such as `tron`. |
| `data[].asset_id` | uuid | The asset, within `network_id`. |
| `data[].asset` | string | The asset's `code`, such as `usdt`; two assets of one network can share it. |
| `data[].confirmed` | string | Confirmed money in minus money out, for the whole install: every customer address and the treasury together. |
| `data[].held` | string | Held by payouts and sweep fees in progress. |
| `data[].available` | string | What payouts can use: `confirmed` minus `held`. For native XRP and SOL it also leaves out what the treasury must keep: the XRPL treasury's observed account reserve, or 890,880 lamports on Solana, which covers its rent-exempt minimum. On XRP it also leaves out the base reserve that each deposit address paid in XRP keeps, since no sweep can move it. `0` while `spendable` is `false`. |
| `data[].spendable` | boolean | `false` while payouts cannot draw on this balance: before its first confirmed movement; while a reorganisation undoes a payout, or a sweep on any network but Bitcoin; while the network's scanner has stopped (stale, halted or failing) or is at least its confirmation count behind; while a database restore's recovery waits for the operator to accept it; or while `confirmed` minus `held` is below the treasury's floor. On XRPL it is also `false` until the treasury's reserve has been observed. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "network": "bitcoin",
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset": "btc",
      "confirmed": "0.55",
      "held": "0",
      "available": "0.55",
      "spendable": true
    }
  ]
}
```
