---
title: "Webhooks"
---

# Webhooks

## List webhook endpoints {#listwebhookendpoints}

`listWebhookEndpoints` · `GET /api/v1/webhook-endpoints` · scope `webhooks:manage`

Never returns a secret. A disabled endpoint stays listed: endpoints
are never deleted.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `status` | enum | Optional. Only active or only disabled endpoints. One of `active`, `disabled`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-endpoints" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of endpoints, newest first. |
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
| `data[].url` | uri | The scheme it was registered with, `http` or `https`. |
| `data[].description` | string or null |  |
| `data[].status` | enum | One of `active`, `disabled`. |
| `data[].events` | enum[] or null | One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |
| `data[].created_at` | date-time |  |
| `data[].updated_at` | date-time | Moves on each change, a rotation and a disable included. |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
      "url": "https://example.com/fiatless/events",
      "description": "Order service",
      "status": "active",
      "events": null,
      "created_at": "2026-12-09T07:41:51.577235Z",
      "updated_at": "2026-12-09T07:41:51.577235Z"
    }
  ],
  "next_cursor": null
}
```

## Register webhook endpoint {#registerwebhookendpoint}

`registerWebhookEndpoint` · `POST /api/v1/webhook-endpoints` · scope `webhooks:manage`

Returns the new endpoint and its signing `secret`. Only this call and
`rotateWebhookEndpointSecret` return a secret: the install derives it
and never stores it. Store it before you handle the response.

`events` lists the event types the endpoint receives; left out or
`null`, it receives every type, one a later release adds included. A
list never grows by itself: a type added later reaches only endpoints
that receive every type.

The URL of an active endpoint again answers `200` with that endpoint
and no secret, whichever key sends it, and sets the `description` and
`events` the body sends; what it leaves out keeps its value. Another
spelling of it is the same URL too: another case of the host, a
trailing dot on it, `:443` (`:80` over `http`), an escaped letter or
an empty `?`; `url` returns the one spelling the install stores. The
URL of a disabled endpoint registers a new endpoint, with its own `id`
and `secret`. To replace a lost secret, call
`rotateWebhookEndpointSecret`. The call takes no `Idempotency-Key`,
because a stored response would keep the secret. The install records
which key registered an endpoint and which changed it.

The URL must be `http` or `https`, with no credentials and no fragment.
Over `http` the event bodies cross the network in clear text; the
signature still proves them. At most 50 endpoints can be active; one
more answers `409` with `webhook_endpoint_limit_reached`, even when two
calls race.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `url` | uri | Required. Must be `http` or `https`, with no credentials and no fragment; over `http` the event bodies cross the network in clear text. It must reach a public address, or a private one the install's operator allows: each delivery checks the address it connects to. A host that is not ASCII (write an internationalized name in its `xn--` form), a private address literal the operator does not allow, a port outside 1 to 65535, a `.` or `..` path segment or a malformed escape answers `400` naming `url` and why. |
| `description` | string | Optional. Sent again with an active endpoint's URL, it sets the description; `""` clears it. Control, format (such as bidirectional or zero-width), line separator and replacement (U+FFFD) characters are refused. |
| `events` | enum[] or null | Optional. One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-endpoints" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{
  "url": "$URL"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The URL's active endpoint, with what the body set; no secret. |
| `201` | The endpoint is registered; the body carries its signing secret. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `url` | uri | The scheme it was registered with, `http` or `https`. |
| `description` | string or null |  |
| `status` | enum | One of `active`, `disabled`. |
| `events` | enum[] or null | One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |
| `created_at` | date-time |  |
| `updated_at` | date-time | Moves on each change, a rotation and a disable included. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": "Order service",
  "status": "active",
  "events": null,
  "created_at": "2026-12-09T07:41:51.577235Z",
  "updated_at": "2026-12-09T07:41:51.577235Z"
}
```

## Update webhook endpoint {#updatewebhookendpoint}

`updateWebhookEndpoint` · `POST /api/v1/webhook-endpoints/{id}` · scope `webhooks:manage`

Sets the `description` and `events` the body sends; what it leaves out
keeps its value, and `description` `""` clears it. A body that sends
neither answers `400`. The endpoint's URL and secret stay as they are.
A disabled endpoint answers `409` with `webhook_endpoint_disabled`.
The install records which key made each change.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `description` | string | Optional. The new description; `""` clears it. Control, format (such as bidirectional or zero-width), line separator and replacement (U+FFFD) characters are refused. |
| `events` | enum[] or null | Optional. One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-endpoints/$WEBHOOK_ENDPOINT_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The endpoint as it is now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `url` | uri | The scheme it was registered with, `http` or `https`. |
| `description` | string or null |  |
| `status` | enum | One of `active`, `disabled`. |
| `events` | enum[] or null | One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |
| `created_at` | date-time |  |
| `updated_at` | date-time | Moves on each change, a rotation and a disable included. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": "Order service",
  "status": "active",
  "events": [
    "transaction.detected",
    "transaction.confirmed",
    "transaction.reverted",
    "payout.needs_approval",
    "payout.queued",
    "payout.broadcast",
    "payout.confirmed",
    "payout.failed"
  ],
  "created_at": "2026-12-09T07:41:51.577235Z",
  "updated_at": "2026-12-09T07:41:54.937222Z"
}
```

## Disable webhook endpoint {#disablewebhookendpoint}

`disableWebhookEndpoint` · `POST /api/v1/webhook-endpoints/{id}/disable` · scope `webhooks:manage`

Stops delivery to one endpoint. It takes no body. Endpoints are never
deleted, so the record of what was sent to them survives, and
disabling again succeeds. A disabled endpoint stays disabled: to
receive events at its URL again, register the URL, which makes a new
endpoint.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS -X POST "$FIATLESS_URL/api/v1/webhook-endpoints/$WEBHOOK_ENDPOINT_ID/disable" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The endpoint is disabled. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `url` | uri | The scheme it was registered with, `http` or `https`. |
| `description` | string or null |  |
| `status` | enum | One of `active`, `disabled`. |
| `events` | enum[] or null | One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |
| `created_at` | date-time |  |
| `updated_at` | date-time | Moves on each change, a rotation and a disable included. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": "Order service",
  "status": "disabled",
  "events": [
    "transaction.detected",
    "transaction.confirmed",
    "transaction.reverted",
    "payout.needs_approval",
    "payout.queued",
    "payout.broadcast",
    "payout.confirmed",
    "payout.failed"
  ],
  "created_at": "2026-12-09T07:41:51.577235Z",
  "updated_at": "2026-12-09T07:41:54.975227Z"
}
```

## Rotate endpoint secret {#rotatewebhookendpointsecret}

`rotateWebhookEndpointSecret` · `POST /api/v1/webhook-endpoints/{id}/rotate-secret` · scope `webhooks:manage`

Events are signed with the new secret at once, so deploy it before the
next event arrives; only a delivery already on its way still carries
the old signature. Only this endpoint changes. This is also how to
replace a lost secret: no call returns an endpoint's current one. A
disabled endpoint answers `409` with `webhook_endpoint_disabled`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS -X POST "$FIATLESS_URL/api/v1/webhook-endpoints/$WEBHOOK_ENDPOINT_ID/rotate-secret" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The endpoint with its new secret. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `url` | uri | The scheme it was registered with, `http` or `https`. |
| `description` | string or null |  |
| `status` | enum | One of `active`, `disabled`. |
| `events` | enum[] or null | One of `wallet.deposit_credited`, `wallet.deposit_credit_reversed`, `transaction.detected`, `transaction.confirmed`, `transaction.reverted`, `payout.needs_approval`, `payout.queued`, `payout.broadcast`, `payout.confirming`, `payout.confirmed`, `payout.failed`, `payout.reorg_detected`, `payout.reorg_resolved`. |
| `created_at` | date-time |  |
| `updated_at` | date-time | Moves on each change, a rotation and a disable included. |
| `secret` | string | Signs every event sent to this endpoint, as Standard Webhooks defines: `whsec_` and the base64 of the 32 key bytes, so the official libraries take it as it is. Only the registration that creates the endpoint and a rotation return it: the install derives it and never stores it. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": "Order service",
  "status": "active",
  "events": [
    "transaction.detected",
    "transaction.confirmed",
    "transaction.reverted",
    "payout.needs_approval",
    "payout.queued",
    "payout.broadcast",
    "payout.confirmed",
    "payout.failed"
  ],
  "created_at": "2026-12-09T07:41:51.577235Z",
  "updated_at": "2026-12-09T07:41:54.957627Z",
  "secret": "whsec_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
}
```

## Send test event {#sendwebhooktestevent}

`sendWebhookTestEvent` · `POST /api/v1/webhook-endpoints/{id}/test` · scope `webhooks:manage`

Sends one `endpoint.test` event to this endpoint, whatever its
`events`, signed and retried like every event, so you can check your
signature code and your answer before a payment arrives. It answers
with the new delivery, which `listWebhookDeliveries` and
`getWebhookDelivery` show too. A disabled endpoint answers `409` with
`webhook_endpoint_disabled`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS -X POST "$FIATLESS_URL/api/v1/webhook-endpoints/$WEBHOOK_ENDPOINT_ID/test" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `201` | The test event's delivery, pending. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">201 Created</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `endpoint_id` | uuid |  |
| `event` | object |  |
| `event.id` | uuid | The event's `id`, also sent as the `webhook-id` header. An event has one delivery per endpoint, and one per replay. |
| `event.type` | any | An event type an endpoint can choose, or `endpoint.test`, which `sendWebhookTestEvent` sends. |
| `event.occurred_at` | date-time | When the event happened, not when it was delivered. |
| `status` | enum | `delivered`, `failed` and `superseded` are final. `failed` is the dead-letter list: those deliveries are never retried on their own. `superseded` is a `transaction.detected` that was never sent, because a later `transaction.confirmed` or `transaction.reverted` of its payment came first to the same endpoint and carries its state; it is not replayed. One of `pending`, `delivering`, `delivered`, `failed`, `superseded`. |
| `attempt_count` | integer | Attempts made; the 12th that fails moves the delivery to `failed`. |
| `last_status_code` | integer or null | Your endpoint's last HTTP status. Its body is never stored. |
| `last_error_code` | enum or null | Why the last attempt failed, never text from a response body; null once delivered. One of `endpoint_unreachable`, `endpoint_rejected`, `endpoint_gone`, `delivery_lease_expired`, `envelope_encode_failed`, `signature_unavailable`. |
| `last_attempt_at` | date-time or null |  |
| `next_attempt_at` | date-time or null | Set only while `pending`; each retry waits twice as long as the last. |
| `completed_at` | date-time or null | When the delivery ended, as `status` says; null until then. |
| `replayed_from_delivery_id` | uuid or null | The delivery this replay came from, which is never changed; null on a first delivery. |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |

<p class="fl-caption">Example · 201 Created</p>

```json
{
  "id": "7380d7e1-6292-5503-a55b-d2c27400f7f6",
  "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "status": "pending",
  "attempt_count": 0,
  "last_status_code": null,
  "last_error_code": null,
  "last_attempt_at": null,
  "next_attempt_at": "2026-12-09T07:41:52.381482Z",
  "completed_at": null,
  "replayed_from_delivery_id": null,
  "created_at": "2026-12-09T07:41:52.381482Z",
  "updated_at": "2026-12-09T07:41:52.381482Z",
  "event": {
    "id": "b3d31a6a-35d9-5401-951d-942a7cbf54f2",
    "type": "endpoint.test",
    "occurred_at": "2026-12-09T07:41:52.380422Z"
  }
}
```

## List webhook deliveries {#listwebhookdeliveries}

`listWebhookDeliveries` · `GET /api/v1/webhook-deliveries` · scope `webhooks:manage`

One row per event and endpoint, newest first. It tells an event never
sent apart from one your endpoint refused until the attempts ran out.

`status=failed` is the dead-letter list: those deliveries used every
attempt, 12, and are never retried on their own. Replay one with
`replayWebhookDelivery`.

A delivery is removed 30 days after it ends, so the list holds what is
pending, being sent, or ended in the last 30 days. A dead letter whose
replay is still listed stays as long as that replay.

Your endpoint's response body is never stored: `last_status_code` and
`last_error_code` are all that is kept. No signing material appears.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `endpoint_id` | uuid | Optional. Restrict to one destination; an unknown one answers `400` with `error.field`. |
| `event_id` | uuid | Optional. One event's deliveries, by the `id` in its body and its `webhook-id` header; an unknown one answers `400` with `error.field`. |
| `event_type` | any | Optional. One event type's deliveries; a type no endpoint receives answers `400` with `error.field`. |
| `status` | enum | Optional. `delivered`, `failed` and `superseded` are final. `failed` is the dead-letter list: those deliveries are never retried on their own. `superseded` is a `transaction.detected` that was never sent, because a later `transaction.confirmed` or `transaction.reverted` of its payment came first to the same endpoint and carries its state; it is not replayed. One of `pending`, `delivering`, `delivered`, `failed`, `superseded`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-deliveries" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of deliveries, newest first. |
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
| `data[].endpoint_id` | uuid |  |
| `data[].event` | object |  |
| `data[].event.id` | uuid | The event's `id`, also sent as the `webhook-id` header. An event has one delivery per endpoint, and one per replay. |
| `data[].event.type` | any | An event type an endpoint can choose, or `endpoint.test`, which `sendWebhookTestEvent` sends. |
| `data[].event.occurred_at` | date-time | When the event happened, not when it was delivered. |
| `data[].status` | enum | `delivered`, `failed` and `superseded` are final. `failed` is the dead-letter list: those deliveries are never retried on their own. `superseded` is a `transaction.detected` that was never sent, because a later `transaction.confirmed` or `transaction.reverted` of its payment came first to the same endpoint and carries its state; it is not replayed. One of `pending`, `delivering`, `delivered`, `failed`, `superseded`. |
| `data[].attempt_count` | integer | Attempts made; the 12th that fails moves the delivery to `failed`. |
| `data[].last_status_code` | integer or null | Your endpoint's last HTTP status. Its body is never stored. |
| `data[].last_error_code` | enum or null | Why the last attempt failed, never text from a response body; null once delivered. One of `endpoint_unreachable`, `endpoint_rejected`, `endpoint_gone`, `delivery_lease_expired`, `envelope_encode_failed`, `signature_unavailable`. |
| `data[].last_attempt_at` | date-time or null |  |
| `data[].next_attempt_at` | date-time or null | Set only while `pending`; each retry waits twice as long as the last. |
| `data[].completed_at` | date-time or null | When the delivery ended, as `status` says; null until then. |
| `data[].replayed_from_delivery_id` | uuid or null | The delivery this replay came from, which is never changed; null on a first delivery. |
| `data[].created_at` | date-time |  |
| `data[].updated_at` | date-time |  |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "7380d7e1-6292-5503-a55b-d2c27400f7f6",
      "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
      "status": "delivered",
      "attempt_count": 1,
      "last_status_code": 204,
      "last_error_code": null,
      "last_attempt_at": "2026-12-09T07:41:52.401066Z",
      "next_attempt_at": null,
      "completed_at": "2026-12-09T07:41:52.404448Z",
      "replayed_from_delivery_id": null,
      "created_at": "2026-12-09T07:41:52.381482Z",
      "updated_at": "2026-12-09T07:41:52.404448Z",
      "event": {
        "id": "b3d31a6a-35d9-5401-951d-942a7cbf54f2",
        "type": "endpoint.test",
        "occurred_at": "2026-12-09T07:41:52.380422Z"
      }
    },
    {
      "id": "1e0429a6-0a8b-52d5-a02b-59f3e3bce770",
      "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
      "status": "delivered",
      "attempt_count": 1,
      "last_status_code": 204,
      "last_error_code": null,
      "last_attempt_at": "2026-12-09T07:41:52.236405Z",
      "next_attempt_at": null,
      "completed_at": "2026-12-09T07:41:52.239774Z",
      "replayed_from_delivery_id": null,
      "created_at": "2026-12-09T07:41:52.228098Z",
      "updated_at": "2026-12-09T07:41:52.239775Z",
      "event": {
        "id": "d966c553-8339-54fd-9b2d-10c80715fdc7",
        "type": "payout.queued",
        "occurred_at": "2026-12-09T07:41:52.195156Z"
      }
    }
  ],
  "next_cursor": null
}
```

## Get webhook delivery {#getwebhookdelivery}

`getWebhookDelivery` · `GET /api/v1/webhook-deliveries/{id}` · scope `webhooks:manage`

One delivery with its event's body exactly as each attempt sends it.
Each attempt signs that body anew, so no signature is shown. A
delivery that ended more than 30 days ago is removed and answers
`404`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-deliveries/$WEBHOOK_DELIVERY_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The delivery and the event it sends. |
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
| `endpoint_id` | uuid |  |
| `event` | object | The body each attempt sends, as the event catalog documents it. |
| `event.id` | uuid |  |
| `event.type` | any | An event type an endpoint can choose, or `endpoint.test`, which `sendWebhookTestEvent` sends. |
| `event.occurred_at` | date-time |  |
| `event.data` | object |  |
| `status` | enum | `delivered`, `failed` and `superseded` are final. `failed` is the dead-letter list: those deliveries are never retried on their own. `superseded` is a `transaction.detected` that was never sent, because a later `transaction.confirmed` or `transaction.reverted` of its payment came first to the same endpoint and carries its state; it is not replayed. One of `pending`, `delivering`, `delivered`, `failed`, `superseded`. |
| `attempt_count` | integer | Attempts made; the 12th that fails moves the delivery to `failed`. |
| `last_status_code` | integer or null | Your endpoint's last HTTP status. Its body is never stored. |
| `last_error_code` | enum or null | Why the last attempt failed, never text from a response body; null once delivered. One of `endpoint_unreachable`, `endpoint_rejected`, `endpoint_gone`, `delivery_lease_expired`, `envelope_encode_failed`, `signature_unavailable`. |
| `last_attempt_at` | date-time or null |  |
| `next_attempt_at` | date-time or null | Set only while `pending`; each retry waits twice as long as the last. |
| `completed_at` | date-time or null | When the delivery ended, as `status` says; null until then. |
| `replayed_from_delivery_id` | uuid or null | The delivery this replay came from, which is never changed; null on a first delivery. |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "7380d7e1-6292-5503-a55b-d2c27400f7f6",
  "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "status": "delivered",
  "attempt_count": 1,
  "last_status_code": 204,
  "last_error_code": null,
  "last_attempt_at": "2026-12-09T07:41:52.401066Z",
  "next_attempt_at": null,
  "completed_at": "2026-12-09T07:41:52.404448Z",
  "replayed_from_delivery_id": null,
  "created_at": "2026-12-09T07:41:52.381482Z",
  "updated_at": "2026-12-09T07:41:52.404448Z",
  "event": {
    "id": "b3d31a6a-35d9-5401-951d-942a7cbf54f2",
    "type": "endpoint.test",
    "occurred_at": "2026-12-09T07:41:52.380422Z",
    "data": {
      "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"
    }
  }
}
```

## Replay webhook delivery {#replaywebhookdelivery}

`replayWebhookDelivery` · `POST /api/v1/webhook-deliveries/{id}/replay` · scope `webhooks:manage`

Sends the same event to the same endpoint again, as a new delivery
with its own `X-Fiatless-Delivery-Id` and the same event `id`, whose
`replayed_from_delivery_id` names this one. The delivery it came from
is left as it was. The install records which key asked for each
replay.

Calling it twice is safe: the first call answers `201` with the
replay, the second `200` with the same delivery, and sends nothing
more.

A `failed` or a `delivered` delivery can be replayed: a pending,
delivering or superseded one answers `409` with
`webhook_delivery_not_failed`. A disabled endpoint answers `409` with
`webhook_endpoint_disabled`: register its URL again instead. A
delivery that ended more than 30 days ago is removed, and replaying it
answers `404`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS -X POST "$FIATLESS_URL/api/v1/webhook-deliveries/$WEBHOOK_DELIVERY_ID/replay" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The replay an earlier call made, as it is now. |
| `201` | The replay this call made. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `endpoint_id` | uuid |  |
| `event` | object |  |
| `event.id` | uuid | The event's `id`, also sent as the `webhook-id` header. An event has one delivery per endpoint, and one per replay. |
| `event.type` | any | An event type an endpoint can choose, or `endpoint.test`, which `sendWebhookTestEvent` sends. |
| `event.occurred_at` | date-time | When the event happened, not when it was delivered. |
| `status` | enum | `delivered`, `failed` and `superseded` are final. `failed` is the dead-letter list: those deliveries are never retried on their own. `superseded` is a `transaction.detected` that was never sent, because a later `transaction.confirmed` or `transaction.reverted` of its payment came first to the same endpoint and carries its state; it is not replayed. One of `pending`, `delivering`, `delivered`, `failed`, `superseded`. |
| `attempt_count` | integer | Attempts made; the 12th that fails moves the delivery to `failed`. |
| `last_status_code` | integer or null | Your endpoint's last HTTP status. Its body is never stored. |
| `last_error_code` | enum or null | Why the last attempt failed, never text from a response body; null once delivered. One of `endpoint_unreachable`, `endpoint_rejected`, `endpoint_gone`, `delivery_lease_expired`, `envelope_encode_failed`, `signature_unavailable`. |
| `last_attempt_at` | date-time or null |  |
| `next_attempt_at` | date-time or null | Set only while `pending`; each retry waits twice as long as the last. |
| `completed_at` | date-time or null | When the delivery ended, as `status` says; null until then. |
| `replayed_from_delivery_id` | uuid or null | The delivery this replay came from, which is never changed; null on a first delivery. |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "231c2a54-2f63-5935-9a7f-ce50c11a589b",
  "endpoint_id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "status": "delivered",
  "attempt_count": 1,
  "last_status_code": 204,
  "last_error_code": null,
  "last_attempt_at": "2026-12-09T07:41:52.468976Z",
  "next_attempt_at": null,
  "completed_at": "2026-12-09T07:41:52.472408Z",
  "replayed_from_delivery_id": "7380d7e1-6292-5503-a55b-d2c27400f7f6",
  "created_at": "2026-12-09T07:41:52.451077Z",
  "updated_at": "2026-12-09T07:41:52.472408Z",
  "event": {
    "id": "b3d31a6a-35d9-5401-951d-942a7cbf54f2",
    "type": "endpoint.test",
    "occurred_at": "2026-12-09T07:41:52.380422Z"
  }
}
```
