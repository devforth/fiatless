---
title: "Webhooks"
external: [COMPRESSION_ERROR]
---

# Webhooks

Events and deliveries that are late, and deliveries the receiver refused.

## OutboxNotDraining {#outboxnotdraining}

An event or its delivery is over 15 minutes late, so merchants hear of payments and payouts late. Nothing is lost. The
`late` label says which: `unpublished event`, or `webhook delivery`. Each pages on its own.

```sql
SELECT count(*) AS unpublished, min(occurred_at) AS oldest FROM outbox_events WHERE published_at IS NULL;
-- How far behind each active endpoint is
SELECT endpoint.id, endpoint.url, count(*) AS due,
       clock_timestamp() - min(delivery.next_attempt_at) AS oldest
  FROM webhook_deliveries AS delivery
  JOIN webhook_endpoints AS endpoint ON endpoint.id = delivery.webhook_endpoint_id
 WHERE endpoint.status = 'active' AND delivery.status = 'pending'
   AND delivery.attempt_count < delivery.max_attempts
   AND delivery.next_attempt_at <= clock_timestamp()
 GROUP BY endpoint.id, endpoint.url ORDER BY oldest DESC;
```

- **Events are unpublished, or every endpoint is behind.** The `webhook-delivery` lane fails: read its `last_error` in
  `task_health` ([LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)).
- **One endpoint is behind.** It answers slowly. Each replica drains each endpoint on its own, 4 deliveries at a time, so
  4 answers at a time per replica is all it gets (80 a second at 50 ms an answer). The receiver should answer `2xx` at
  once and work after. `disableWebhookEndpoint` stops its deliveries for good.
- **Every endpoint falls behind slowly.** There are more events than the replicas deliver, often a flood of tiny deposits.
  Another replica adds 4 deliveries at a time per endpoint. An endpoint that does not need pending payments can leave out
  `transaction.detected` (`updateWebhookEndpoint`).

## WebhookDeliveriesFailing {#webhookdeliveriesfailing}

Deliveries ran out of attempts in the last hour. It is usually the receiver. Look at one endpoint before you call it an
outage. The alert clears an hour after the last new failure.

- `endpoint_unreachable`: nothing answered. The log names the `cause`: a certificate, a name that does not resolve, a
  refused connection, a timeout, or too large response headers (`COMPRESSION_ERROR` over HTTP/2).
- `endpoint_rejected`: it answered something other than `2xx`; `last_status_code` has the status. A receiver that starts to
  refuse everything with `400`, `401` or `403` usually checks the signature with an old secret. The secret changes when
  someone rotates it, when the endpoint is registered anew, and when `WEBHOOK_SIGNING_KEY` changes
  ([Compromise](../incidents/compromise.md#webhook-signing-key)). Rotate it once more and give the receiver the new one. A
  receiver whose clock is over 5 minutes off refuses every delivery too.
- `endpoint_gone`: it answered `410`, which ends the delivery at once.
- `delivery_lease_expired`: the replica stopped during the last attempt.

Once the receiver is fixed, send the failed deliveries again: **Send again** on the console's **Webhooks** page, or the API.

Each run of the lane removes up to 1000 deliveries that ended more than 30 days ago, so replay before then.
