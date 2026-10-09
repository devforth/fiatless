# Receive events

Register an https URL with `registerWebhookEndpoint`, and the install POSTs a signed JSON event to it for each change. If your server is down, each event is retried for about {{ facts.webhook_last_attempt_after }}, then kept for replay.

## What arrives

Each active endpoint gets every event published after it was registered. The URL must resolve to a public address.

| Field | Meaning |
|---|---|
| `id` | The event's ID. Deduplicate on it. |
| `type` | The event type, such as `withdrawal.confirmed` |
| `aggregate_type` | `deposit_wallet`, `chain_transaction` or `withdrawal` |
| `aggregate_id` | The ID of that customer address, payment or payout |
| `schema_version` | The version of `data` |
| `occurred_at` | When the change happened, not when it was sent. Two events for one customer address, payment or payout never share it: changes made together read in the order they were made. |
| `data` | The event's own fields: see [wallet](/webhooks/events/wallet), [payment](/webhooks/events/transaction) and [payout](/webhooks/events/withdrawal) events |

| Header | Value |
|---|---|
| `X-Fiatless-Signature` | The signature to [verify](/webhooks/signatures) before you trust the body |
| `X-Fiatless-Event-Id` | Same as `id` |
| `X-Fiatless-Event-Type` | Same as `type` |
| `X-Fiatless-Delivery-Id` | This delivery; a replay gets a new one |
| `X-Fiatless-Attempt` | The attempt number within this delivery |
| `Content-Type` | `application/json` |
| `User-Agent` | `fiatless-webhooks/1` |

## Answer

Store the event, then answer `2xx` within {{ facts.webhook_timeout_s }} s. Do slow work after you answer.

| Your answer | Result |
|---|---|
| `2xx` in time | Delivered |
| `410` | This delivery stops at once and is dead-lettered. Later events still arrive. |
| Anything else, a redirect included, or no answer in time | Retried |

Delivery is at least once, and order is not guaranteed. Deduplicate on `id`, and read the customer address, payment or payout for its current state.

## Retries

The first retry comes {{ facts.webhook_first_retry_s }} s after a failed attempt, and each wait doubles. After {{ facts.webhook_max_attempts }} attempts the delivery is dead-lettered; the last attempt comes about {{ facts.webhook_last_attempt_after }} after the first.

`listWebhookDeliveries` with `status=failed` lists dead letters. `replayWebhookDelivery` sends one again, with the same event `id` and a new `X-Fiatless-Delivery-Id`.
