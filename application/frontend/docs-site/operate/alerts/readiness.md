---
title: "Readiness"
---

# Readiness

The scrape, the replicas and the alerting path itself.

## FiatlessScrapeFailing {#fiatlessscrapefailing}

The scrape stopped answering, so every other alert here is blind and should be
treated as unknown rather than clear.

`GET /api/v1/admin/metrics` requires the `admin:metrics` scope and fails the
whole response — `503 # metrics unavailable` — if any single query fails,
rather than serving a partial one. A missing series would otherwise read as a
zero backlog.

1. Confirm the replica is up at all: `GET /livez` (never touches a dependency).
2. `GET /readyz` — if `database` is failing, this is a database incident.
3. Check the process logs for `collect <metric>: ...`. A `permission denied for
   table` here means the runtime role is missing a `SELECT` grant, which takes
   down the entire scrape.
   `collect unswept deposits: no read has
   finished in 10m0s` means the deposit read beside the scrape keeps failing:
   the earlier `the unswept deposits read failed` lines name why (see
   [DepositsNotSwept](sweeps.md#depositsnotswept)).

## FiatlessTargetDown {#fiatlesstargetdown}

Prometheus could not scrape one replica for five minutes (`up == 0`) while
it served `fiatless_up` some time in the last day, so the rule needs no job
name. [FiatlessScrapeFailing](#fiatlessscrapefailing) fires only once no replica answers; this one
names the replica that stopped, while the others may still answer.

1. `GET /livez` on that replica. No answer: the process or its host is down,
   or it restarts in a loop (exit code 75 is a deliberate restart, see
   [Deploy](../install/deploy.md)).
2. It answers: the scrape itself fails. A `503 # metrics unavailable` is
   [FiatlessScrapeFailing](#fiatlessscrapefailing)'s step 3; a `401` or `403` means the scrape's key
   lost the `admin:metrics` scope; a timeout means the replica answers slower
   than the scrape's timeout.

A target that has not served `fiatless_up` for a day drops out of this rule;
[FiatlessScrapeFailing](#fiatlessscrapefailing) still covers the last replica.

## Watchdog {#watchdog}

Always firing, on purpose. Route it to a dead man's switch outside this
monitoring stack (a service that pages when the alert stops arriving), never to
a person: when Prometheus, its rule evaluation or the alert delivery path stops,
no other alert here can reach anyone, and only its silence says so.

## ReplicaNotReady {#replicanotready}

The replica that answered the scrape has said "not ready" on `GET /readyz` for
five minutes: `fiatless_ready` is 1 while it answers `ready` and 0 while it
answers `starting` or `degraded`. `starting` lasts until every scheduled lane
records its first outcome, and the lanes start at once, so five minutes of it
is not a rollout.

1. `GET /readyz` on that replica with a key that holds `admin:metrics`: the
   body names the check that decided; follow
   [Before anything else](index.md#before-anything-else).
2. A `chains` failure names a network left out at startup, or a network the
   database scanned before that this replica does not run (`scanned before but
   not run here`). It stays until you act: fix the cause and recreate the `api`
   as [Before anything else](index.md#before-anything-else) says, or retire a network the deployment no
   longer runs
   ([Deploy](../install/deploy.md#a-network-nothing-runs)).
3. A `tasks` failure clears by itself once the lane is healthy again; its
   reason is in `task_health.last_error`.

Scrape each replica directly. Behind a load balancer that routes on readiness
the not-ready replica is never scraped, and this alert cannot fire.
