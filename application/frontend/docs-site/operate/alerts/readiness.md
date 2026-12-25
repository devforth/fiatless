---
title: "Readiness"
---

# Readiness

The scrape, the replicas and the alerting path itself.

## FiatlessTargetDown {#fiatlesstargetdown}

Prometheus could not scrape a replica for five minutes. The alert names the replica. With none named, no replica
answers at all and every other alert here is blind: treat them as unknown, not as clear.

1. `GET /livez` on the replica. No answer: the process or its host is down, or it restarts in a loop (exit code 75 is a
   deliberate restart, see [Deploy](../install/deploy.md)).
2. It answers, and the scrape gets `401` or `403`: the scrape's key lost the `admin:metrics` scope. A timeout: the
   replica answers slower than the scrape's timeout.
3. The scrape gets `503 # metrics unavailable`: one of its queries failed. The whole answer fails with it, since a
   missing series would read as a zero backlog. The api's log says which, as `collect <metric>: ...`. `permission
   denied for table` is a missing `SELECT` grant. `collect unswept deposits: no read has finished in 10m0s` is a slow
   database: the `the unswept deposits read failed` lines before it say why.

A replica gone for a day drops out of the alert while another one answers.

## Watchdog {#watchdog}

It always fires, on purpose. Route it to a dead man's switch outside this monitoring stack: a service that pages when
the alert stops arriving. When Prometheus or the delivery path stops, no other alert here can reach anyone, and only
this silence says so.

## ReplicaNotReady {#replicanotready}

A replica has answered `GET /readyz` with `starting` or `degraded` for five minutes. A rollout is shorter than that.

1. Read `/readyz` on that replica with a key that holds `admin:metrics`. It names the check that failed:
   [Before anything else](index.md#before-anything-else).
2. `chains` names a network left out at startup, or one the database scanned before that nothing runs now (`scanned
   before but not run here`). Fix the cause and [recreate the `api`](../install/configuration.md#apply-a-change), or
   retire the network ([A network nothing runs](../install/deploy.md#a-network-nothing-runs)).
3. `tasks` clears by itself once the lane is healthy. Its reason is in `task_health.last_error`.

Scrape each replica directly. Behind a load balancer that routes on readiness, a replica that is not ready is never
scraped and this alert cannot fire.
