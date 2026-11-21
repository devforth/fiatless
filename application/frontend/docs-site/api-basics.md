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

A paged list returns `data` and a `page` object. While `has_more` is `true`, call again with `cursor` set to `next_cursor` and the same filters. Set `limit` to change the page size; `listBalances` returns every row at once.

## Request IDs

Every response carries `X-Request-ID`, and an error body repeats it as `request_id`. Send your own to trace a call. The install replaces one that is too long or has characters other than letters, digits, `.`, `_` and `-`.

## Errors

A request body must be JSON sent with `Content-Type: application/json`, or the call gets `415` with `unsupported_media_type`. An unknown field or query parameter gets `400` with `invalid_request`.

Every error has this body. Branch on `code`; `message` is for people.

```json
{
  "error": { "code": "invalid_request", "message": "invalid request field: amount" },
  "request_id": "9481da45-9ae5-4fce-a252-0190235a8f45"
}
```

<!--@include: ./.generated/errors.md-->
