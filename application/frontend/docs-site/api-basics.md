# API basics

Send your API key as a bearer token, plus an `Idempotency-Key` on `createWallet` and `createWithdrawal`. Page through lists with `cursor`, and branch on the error `code`.

## Keys and scopes

Send `Authorization: Bearer <key>` with every call. A missing or unknown key gets `401` with `authentication_required`; a key without the call's scope gets `403` with `permission_denied`.

| Scope | Allows |
|---|---|
| `ledger:read` | Reading networks, assets, rates, customer addresses, balances, payments and payouts |
| `wallets:write` | `createWallet` |
| `withdrawals:write` | `createWithdrawal` |
| `webhooks:manage` | Webhook endpoints and deliveries. Rotating a secret returns the new one, so give this scope only to the service that holds your secrets |

The install loads its keys when it starts. A new or removed key takes effect only after the operator restarts it.

## Idempotency

`createWallet` and `createWithdrawal` require an `Idempotency-Key` header. The install keeps each key for {{ facts.idempotency_ttl_h }} h.

| You send | You get |
|---|---|
| The same key and body again | The first response, with `Idempotent-Replayed: true` |
| The same key while the first call runs | The first response, once it is stored |
| The same key with another body | `409` with `idempotency_key_conflict` |
| The same key on the other call | A new key: `createWallet` and `createWithdrawal` keep separate keys |
| No key | `400` with `idempotency_key_required` |

::: warning
After {{ facts.idempotency_ttl_h }} h a key is forgotten, and a retried `createWithdrawal` creates a second payout unless it repeats the payout's `external_id`: see [Retry a payout safely](/payouts#retry-a-payout-safely).
:::

`registerWebhookEndpoint` takes no key: the same URL returns the same endpoint, without its secret.

## Lists

A paged list returns `data` and `next_cursor`. While `next_cursor` is not `null`, call again with `cursor` set to it and the same filters. Set `limit` to change the page size; `listBalances` returns every row at once.

## Times

Every time is RFC 3339 in UTC, ending in Z, such as `2026-11-23T12:15:38Z`, in answers and in events alike.

## Request IDs

Every response carries `X-Request-ID`, and an error body repeats it as `request_id`. Send your own to trace a call. The install replaces one that is too long or has characters other than letters, digits, `.`, `_` and `-`.

## Errors

A request body must be JSON sent with `Content-Type: application/json`, or the call gets `415` with `unsupported_media_type`. An unknown field or query parameter gets `400` with `invalid_request`, and so does a filter that names nothing on the install, such as an unknown `wallet_id`; `404` is only for an id in the path, or a network id a create call names; a network or asset code that names nothing on the install gets `400`.

Every error has this body. Branch on `code`; `message` is for people. `field` names the request field the error is about, when there is one: a body member's path, such as `destination.address`, or a parameter's name.

```json
{
  "error": { "code": "invalid_request", "message": "invalid request field: amount", "field": "amount" },
  "request_id": "9481da45-9ae5-4fce-a252-0190235a8f45"
}
```

<!--@include: ./.generated/errors.md-->
