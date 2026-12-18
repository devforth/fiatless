# API basics

Send your API key as a bearer token, an `Idempotency-Key` on `createWallet`, and an `external_id` on `createPayout`. Page through lists with `cursor`, and branch on the error `code`.

## Keys and scopes

Send `Authorization: Bearer <key>` with every call. A missing or unknown key gets `401` with `authentication_required`; a key without the call's scope gets `403` with `permission_denied`.

Call the API from your backend only. A key in a browser, a mobile app or a page's source belongs to whoever looks, with every scope it holds, and the install's operator may let only your backend's addresses reach the API.

| Scope | Allows |
|---|---|
| `ledger:read` | Reading networks, assets, rates, customer addresses, balances, payments and payouts |
| `wallets:write` | `createWallet` |
| `payouts:write` | `createPayout` |
| `webhooks:manage` | Webhook endpoints and deliveries. Rotating a secret returns the new one, so give this scope only to the service that holds your secrets |

Any valid key may call `getKey`, which returns that key's id and scopes, so a client learns what it may call before it calls it.

The install loads its keys when it starts. A new or removed key takes effect only after the operator restarts it ([API keys](./operate/run/access.md#api-keys) says how an operator makes one).

## Idempotency

`createWallet` and `createPayout` each take an optional `Idempotency-Key` header. The install keeps each key for {{ facts.idempotency_ttl_h }} h.

| You send | You get |
|---|---|
| The same key and body again | The first response, with `Idempotent-Replayed: true` |
| The same key while the first call runs | The first response, once it is stored |
| The same key with another body | `409` with `idempotency_key_conflict` |
| The same key on the other call | A new key: `createWallet` and `createPayout` keep separate keys |
| An empty key, or two | `400` with `idempotency_key_required` |

Neither call needs a key. A customer address's network and `external_id` make its retry safe at any age, answering `200` with the address as it is now. A payout's required `external_id` does the same, and a key is forgotten after {{ facts.idempotency_ttl_h }} h. A payout's repeat, by either, answers with the payout as it is now rather than the first response. See [Retry a payout safely](./payouts.md#retry-a-payout-safely).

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
