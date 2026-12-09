---
title: "Webhooks"
external: [COMPRESSION_ERROR]
---

# Webhooks

Events that are not published, and deliveries that are late or refused.

## OutboxNotDraining {#outboxnotdraining}

Events are durable but not being fanned out, so integrators are not being
called. Age is the signal, not count: a busy outbox is healthy, an old one is
not.

```sql
SELECT count(*), min(occurred_at)
  FROM outbox_events WHERE published_at IS NULL;
```

Every api replica runs the webhook delivery lane, since none starts without
`WEBHOOK_SIGNING_KEY`: an outbox that keeps ageing means the lane's runs fail
(see [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)).

## WebhookDeliveriesNotDraining {#webhookdeliveriesnotdraining}

Events were fanned out, but a delivery has waited more than 15 minutes past its
attempt time, so integrators hear of payments and payouts late. Each event
waits as one delivery per active endpoint, and every confirmed payment to a
customer address queues one, whatever its amount: outsider dust fills this
queue too. A payment still short of its policy at its first check queues a
`transaction.detected` as well, except to an endpoint whose `events` leave it
out; one an outcome its endpoint receives overtook ends
`superseded` unsent and is neither due nor failed. Each replica drains each endpoint on its own, 4 deliveries at a
time, and runs again at once while a run ends with work left. A delivery
waiting out a retry, one out of attempts, and one to a disabled endpoint do not
count.

```sql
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

- **Every endpoint is behind:** the lane is not running. Read
  `SELECT state, consecutive_failures, left(last_error, 400) FROM task_health
  WHERE task_name = 'webhook-delivery'` (and see [LaneFailingEveryCycle](lanes.md#lanefailingeverycycle)).
- **One endpoint is behind:** it answers slowly. 4 answers at a time per
  replica is all it gets (80 a second at 50 ms an answer), so one that takes
  seconds falls behind while the others keep up. Make it answer `2xx` at once and do its work after; if it
  cannot, `disableWebhookEndpoint` stops its deliveries for good: those
  waiting are never sent (they stop counting here), so the integrator reads
  the current state of its payments and payouts from the API, and a new
  endpoint receives the events published after it is registered.
- **Every endpoint is a little behind and `due` keeps growing:** more events
  than the replicas deliver. Count recent events by type
  (`SELECT event_type, count(*) FROM outbox_events WHERE occurred_at > now() -
  interval '1 hour' GROUP BY 1`); a flood of `transaction.confirmed` and
  `transaction.detected` is usually dust. Another replica adds 4 deliveries at a time per endpoint.
  An integrator that does not show pending payments can halve a dust flood's
  deliveries: `updateWebhookEndpoint` with `events` listing every type but
  `transaction.detected` stops its `transaction.detected`.

## WebhookDeliveriesFailing {#webhookdeliveriesfailing}

Deliveries exhausted their attempts in the last hour. Usually the receiver, not
us. Confirm with one endpoint before treating it as an outage; a single broken
integrator must not be read as a delivery-lane failure. A failed delivery stays
`failed` after its replay, so the rule counts new failures: it clears an hour
after the last one, whether or not you replayed it.

A delivery that reached no endpoint reads `last_error_code =
'endpoint_unreachable'`. The `api` logs each such attempt at WARN with its
`delivery_id`, `endpoint_id` and the transport's `cause`: an expired or
untrusted certificate, a name that does not resolve or resolves to a non-public
address, a refused connection, a timeout, or response headers over 64 KiB
(`server response headers exceeded`; over HTTP/2 `COMPRESSION_ERROR` or
`response header list larger than advertised limit`). Tell the merchant what the
cause names, then replay.

A delivery the receiver answered with any other status than 2xx reads
`last_error_code = 'endpoint_rejected'`, with the status in `last_status_code`
(a `410` fails the delivery at once, with no retry, as `endpoint_gone`). A receiver
that starts refusing every delivery with `400`, `401` or `403` usually checks
the signature with a secret that is no longer the endpoint's. Fiatless stores no
endpoint secret: it derives each one from `WEBHOOK_SIGNING_KEY`, the endpoint's
id and its secret version. So the secret changes, and a receiver that still
holds the old one refuses every delivery, when:

- the secret is rotated (`rotateWebhookEndpointSecret`, or the console's
  **Webhooks** page): give the receiver the secret the rotation returned;
- the endpoint is registered again as a new endpoint, with a new id: a
  disabled endpoint's URL registered again, or every endpoint registered again
  on a new database. Registering the URL of an active endpoint again keeps it
  and its secret;
- `WEBHOOK_SIGNING_KEY` changes: every endpoint's secret changes at once
  ([Compromise](../incidents/compromise.md#webhook-signing-key)).

A secret that is lost is replaced by rotating it once more. Once the receiver
holds the current secret, replay the failed deliveries. A receiver whose clock
is far off refuses deliveries as too old or too new, whatever their secret: [Verify
signatures](../../webhooks/signatures.md) refuses a time more than 5 minutes from the receiver's clock.

The `failed` count is a running total that `webhook_delivery_totals` keeps as
each delivery ends, so a scrape never reads the delivery history. Each run of
the lane removes up to 1000 deliveries that ended more than 30 days ago (a dead
letter whose replay is still kept stays with it), and the total does not fall
when they go. The count of what the table still holds is
`SELECT status, count(*) FROM webhook_deliveries GROUP BY status`; it reads
every delivery, so expect seconds on a large install.

Replay is supported and is a first-class operation: a replayed delivery is a
new generation of the same event, not an edit of the old one. A delivery whose
replica stopped during its last attempt is dead-lettered with
`last_error_code = 'delivery_lease_expired'` once its lease runs out, so it
reaches this alert; replay it like any other. Nothing should wait pending with
no attempt left:

```sql
-- Should stay empty: what is pending with no attempt left
SELECT id, webhook_endpoint_id, outbox_event_id, last_attempt_at
  FROM webhook_deliveries WHERE status = 'pending' AND attempt_count >= max_attempts;
```

A `superseded` delivery is no failure and the alert does not count it: a
`transaction.detected` the lane did not send because a later
`transaction.confirmed` or `transaction.reverted` of its payment came first.
It is final, and replay refuses it.
