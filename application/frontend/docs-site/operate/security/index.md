---
title: "Security model"
external: [X-Forwarded-Proto]
---

# Security model

What each part of an install holds, what Fiatless leaves to you, and a checklist before real money.

## What each part holds {#what-each-part-holds}

| Part | Holds | Whoever takes it over |
|---|---|---|
| The api | The seeds, the webhook signing key, the API keys' digests | Can take every deposit and treasury on every network |
| The console | Its session secret and its own API key. No seed | Can do what the people who sign in may do |
| The database | Every address, payment and payout, the audit log and the console accounts. No seed | Reads all of it, and so does whoever takes a backup |
| `fiatless migrate` | The schema owner's password | Can rewrite the ledger and the audit log |

The seeds are in the api's memory on every network, so keep its host and its settings to the people who may move the
money. The api logs a warning per seed at each start, and the console shows **Seeds on server**. An external signer is
not in this release.

## The one image {#the-one-image}

The one image runs PostgreSQL, the api and the console in one container, each as its own user. The console gets no seed
and no node setting, and cannot read the api's memory or secrets. The database listens on no network port.

But root in the container, and whoever runs Docker on the host, reaches everything, seeds included. For real money use
the production composition with an external PostgreSQL, or this image on a host nobody else uses
([The host's uids](../install/deploy.md#host-uids)).

## What Fiatless trusts {#trust-boundaries}

- **Your nodes.** It believes what they say ([Nodes](../connect/nodes.md#trust-model)).
- **API keys.** A key may do what its scopes say, from any address. One with `payouts:write` sends payouts up to the
  approval limits, [held payments](../../held-payments.md) it sends to an address counted, and releases the others. One with `webhooks:manage` can register an
  endpoint that receives every event. The api has no rate limit: set one at the proxy.
- **Console accounts.** The seeded `operator` and `merchant` roles may create payouts. Give each person an own account
  and the smallest role ([Roles](../run/access.md#roles)).
- **`/readyz` and the metrics.** Keep them to your own network ([Monitoring](../connect/monitoring.md#endpoints)).

## Signing in, and TLS {#sign-in-and-tls}

Every console account signs in with a password and a code from an authenticator app, and
[failed sign-ins](../run/access.md#too-many-failed-sign-ins) are slowed down. Reach the console only through
[your proxy](../connect/tls-proxy.md), which must:

- send `X-Forwarded-Proto: https`. Without it the session cookie is not `Secure`, and can cross the network in the
  clear;
- overwrite the header that `ADMINFORTH_CLIENT_IP_HEADER` names, such as `X-Real-IP`, and never `X-Forwarded-For`, on
  every request.

Keep the console's port on loopback: over plain HTTP it shows the same sign-in page, without a warning. When the proxy
is down, use an SSH tunnel.

## Who did what {#audit-trail}

Every operator action is in the Audit log, with who, what, and before and after. The api and the console can only add
rows. The schema owner can change them, so keep its password away from daily work.

A command line's `-operator` name is free text. Give each person an own account on the host, and keep the host's own log
of commands.

```sql
SELECT occurred_at, actor_id, action, target_type, target_id, source_ip, after_state
  FROM audit_events
 WHERE occurred_at > now() - interval '1 day'
 ORDER BY occurred_at DESC;
```

## What payout approval does not do {#payout-approval}

[Payout approval](../run/money-lanes.md#payout-approval) holds a payout that passes a limit until a person approves it.

- **One approval sends it.** There is no second approver. An `approver` cannot create a payout, but a `security_admin`
  can approve their own.
- **Under the limits nothing waits.** A stolen key can send payouts up to the limits, and no alert fires before 85% of
  the daily limit. Set the limits to what you can afford to lose, or choose **All manual** while nobody watches.

## Who is told {#notifications}

Fiatless sends you no e-mail, chat message or page. You learn of a problem only from the
[alert rules](../alerts/index.md), through the delivery you set up ([Monitoring](../connect/monitoring.md)), or when you
open the console. Send the alerts to a pager, and the [Watchdog](../alerts/readiness.md#watchdog) to a service that
calls you when it stops, before you take real money.

## Hardening checklist {#hardening}

- A fresh seed for each network, made offline, used nowhere else, and backed up away from the host
  ([Custody](custody.md)).
- Each treasury compared with your own derivation before you fund it ([Check a treasury](custody.md#check-a-treasury)).
- The production composition with an external PostgreSQL that meets the
  [backup requirements](../run/backups-and-recovery.md#requirements), or the one image on a host nobody else uses.
- TLS, the two headers above and request limits at [the proxy](../connect/tls-proxy.md), with `/readyz` and the metrics
  off the internet.
- Nothing but the proxy answers from outside your network ([check it](../connect/tls-proxy.md#from-outside)).
- One API key per caller with the fewest scopes, and personal console accounts with the smallest roles.
- Payout limits you can afford to lose.
- The alerts reach a person, and the Watchdog a dead man's switch.
- Personal accounts on the host, and its own log of commands.
- A [compromise plan](../incidents/compromise.md), written before you need it.
