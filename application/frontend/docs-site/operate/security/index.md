---
title: "Security model"
external: [X-Forwarded-Proto, Strict-Transport-Security, X-Real-IP, X-Forwarded-For]
---

# Security model

What each part of an install holds, where the trust boundaries are, what Fiatless leaves to you, and a hardening
checklist.

## What each part holds {#what-each-part-holds}

| Part | Holds | So whoever reaches it |
|---|---|---|
| The api | Each network's wallet seed and passphrase, in its environment; the webhook signing key; the digests of the API keys; its database role | Takes every deposit and treasury balance on every network whose seed it holds |
| The console | Its database role (`fiatless_admin`), its session secret (`ADMINFORTH_SECRET`) and its key to the api (`FIATLESS_API_KEY`). No seed and no node setting | Acts as the console's people may: a role that may send payouts sends them |
| The database | Every customer address, payment, payout and posting, the audit trail, and the console's accounts with their password hashes and second-factor secrets. No seed | Reads all of it, and with a role's password writes what that role writes; its backups hold the same. Keep it off the internet ([Database](../connect/database.md#requirements)) |
| `fiatless migrate` | The schema owner's role (`fiatless_schema_owner`), which owns every table and may write past every rule the schema keeps | Can rewrite the ledger and the audit trail |

The seeds live in the api process on every network. At every start the api logs one `WARN` per network whose seed it
holds, and the console shows **Seeds on server** beside its mode. An external signer (MPC, HSM or a signing service),
which would keep the keys out of the api, is not in this release. Until then, keep the api's host, its secrets and
its environment to the people who may move the funds ([Custody](custody.md)).

## The one image {#the-one-image}

The one image runs PostgreSQL, the api and the console in one container, each as a user of its own, under a start
script that alone keeps root:

- `postgres` runs the embedded database, reached only through a socket inside the container, with no TCP listener.
- `fiatless` runs the api. The api is not dumpable: it leaves no core dump, and its environment and memory are closed
  even to its own user, so attaching to it needs root's ptrace capability.
- `fiatless-console` runs the console with the console's own settings only: no seed and no node setting reaches it.
- Each secret the image generates on its volume (`/var/lib/fiatless/secrets`) is readable by the one user that reads
  it, and by no other: the api's database password and the webhook signing key by `fiatless`, the console's session
  secret and API key by `fiatless-console`, the database superuser's password by `postgres`. The schema owner's and
  the console's database passwords are root's, and the start script passes each on.

So a console that is broken into reads no seed: a process can read the environment and the memory of another process
of its own user, and the console shares none with the api. Two things this cannot change. The start script keeps
root and every setting you pass, seeds included, and whoever runs Docker on the host (`docker exec`, `docker
inspect`, the volume) reaches all of it. So real money runs the production composition, each part in a container of
its own with an external PostgreSQL, or this image on a host nobody else uses
([The host's uids](../install/deploy.md#host-uids)).

## Trust boundaries {#trust-boundaries}

- **The nodes.** Fiatless believes the nodes you connect, and checks what it can without a second source
  ([Nodes](../connect/nodes.md#trust-model)).
- **API keys.** A key reaches only the scopes its `API_AUTH_KEYS_JSON` entry names, and the api checks nothing else
  about the caller. A key with `payouts:write` requests payouts, which [payout approval](#payout-approval) holds or
  sends; one with `webhooks:manage` registers endpoints that receive every event; the `admin:` scopes reach the
  operator API. The API limits no request rate of its own: limit it at the proxy
  ([TLS and the proxy](../connect/tls-proxy.md)).
- **The console.** It is a payout door: a role that holds `custom:withdrawals.create` sends payouts from the treasury,
  as the seeded `operator` and `merchant` roles do. Give each person their own account and the smallest role.
- **Health and metrics.** `/livez` and `/readyz` answer without a key. `/livez` says only `ok`, so the proxy may serve
  it to anyone. `/readyz` gives each check's name and status, and each check's detail only to a key with
  `admin:metrics`; `/api/v1/admin/metrics` needs that key. Keep both to your own network
  ([Monitoring](../connect/monitoring.md)).

## Signing in, and TLS {#sign-in-and-tls}

Every console account signs in with a password of at least 12 characters and a TOTP code; the first sign-in sets
both. Password guesses are limited per account and client address: five failures from one address hold it back for
15 minutes, and past ten failures from anywhere each try from a browser that never signed in waits longer, up to 15
minutes. The client address is the header `ADMINFORTH_CLIENT_IP_HEADER` names: name one your proxy overwrites on every
request, such as `X-Real-IP`, never `X-Forwarded-For`.

The console speaks plain HTTP behind the proxy that terminates TLS, so it learns that a request came over TLS only
from that proxy. It sends `Strict-Transport-Security` and marks every cookie it sets `Secure` only on a request whose
`X-Forwarded-Proto` header says `https`. Without that header the session cookie can travel over plain HTTP. Make the
proxy set `X-Forwarded-Proto: https` on every request it forwards to the console
([TLS and the proxy](../connect/tls-proxy.md)). A client that forges the header gains nothing: a browser on plain HTTP
ignores `Strict-Transport-Security`.

The console does not warn when someone signs in over plain HTTP from another machine: it shows the same sign-in
page. Keep its port on loopback, as the production composition publishes it, and reach `/admin` only through the
proxy, or through an SSH tunnel to the host when the proxy is down.

## Who did what {#audit-trail}

Every operator action writes an `audit_events` row: who, what, on which target, before and after, and, for a request,
its id, source address and user agent. The api's and the console's database roles may only read and add rows; a
trigger refuses every change and deletion. The schema owner, which owns the table, can still change it, so keep that
role's password away from daily work.

Who a row names depends on the door:

- The console names the person signed in, and the api's row of the same action names the console's key
  (`operator:<key id>`).
- A key's own calls name the key: `operator:<key id>` on its audit rows, and `requested_by` on the payouts and
  customer addresses it created.
- A command names whoever its `-operator` flag says (`cli:<name>`). That name is free text: anyone with a shell where
  Fiatless runs can run any command under any name. Give each operator a personal account on the host, and keep the
  host's own record of who ran what (sudo's log, auditd), since the audit trail cannot tell people apart there.

```sql
SELECT occurred_at, actor_id, action, target_type, target_id, source_ip, after_state
  FROM audit_events
 WHERE occurred_at > now() - interval '1 day'
 ORDER BY occurred_at DESC;
```

## Payout approval {#payout-approval}

Under the shipped mode, **Auto within limits**, a payout that would pass a USD limit, or whose coin has no fresh price,
waits as `needs_approval` (USDT and USDC count as 1 USD and need no price) until a person approves or rejects it on the
console's **Payouts** page ([Payout approval](../run/money-lanes.md#payout-approval)). What it does not do:

- **One approval sends it.** There is no second approver. As seeded, `approver` approves payouts but cannot request one.
  `security_admin` can do both, so nothing stops that person from approving a payout they requested.
  [OnePersonApprovesManyPayouts](../alerts/payouts.md#onepersonapprovesmanypayouts) pages when one person approves five
  or more in ten minutes.
- **Under the limits nothing waits.** A key that leaks can send payouts up to the limits before anyone looks: the
  limits bound the loss, they do not prevent it. A leak shows once a day's payouts pass 85% of the daily limit
  ([PayoutsNearTheDailyLimit](../alerts/payouts.md#payoutsnearthedailylimit)), or once a payout past a limit has waited an
  hour for approval ([PayoutWaitsForApproval](../alerts/payouts.md#payoutwaitsforapproval)). No alert shows a smaller one.
  Set the limits to what you can lose, or **All manual** while you do not watch.

## Who is told {#notifications}

Fiatless notifies nobody by itself: it sends no e-mail, chat or page. It tells merchants through their webhooks, and
it tells you through its metrics and the [alert rules](../alerts/index.md), which reach a person only through the
alert delivery you set up ([Monitoring](../connect/monitoring.md)). The console shows what needs a person on Home,
under **Needs attention**, only to someone who opens it. Route the rules to a pager, and the
[Watchdog](../alerts/readiness.md#watchdog) to a dead man's switch, before the install takes real money.

## Hardening checklist {#hardening}

- Each network's seed generated offline, fresh, used by nothing else, and backed up away from the host
  ([Custody](custody.md)).
- Each network's treasury compared with your own derivation before you fund it
  ([Check a treasury before you fund it](custody.md#check-a-treasury)).
- The production composition with an external PostgreSQL that meets the backup requirements, or the one image on a
  host nobody else uses ([Backups and recovery](../run/backups-and-recovery.md#requirements)).
- TLS at the proxy, `X-Forwarded-Proto` set, the client address header overwritten, request limits per address and
  route, and `/readyz` and the metrics off the internet ([TLS and the proxy](../connect/tls-proxy.md)).
- Nothing but your TLS terminator answers on the host's own addresses, checked from outside your network
  ([From outside](../connect/tls-proxy.md#from-outside)).
- One API key per caller with the fewest scopes, and a plan to revoke one
  ([An API key](../incidents/compromise.md#api-key)).
- Personal console accounts with the smallest roles, and payout approval limits you can afford.
- The alert rules loaded and delivered to a person, the Watchdog to a dead man's switch.
- Personal host accounts for everyone who runs a command, and the host's own log of commands.
- A [compromise plan](../incidents/compromise.md) written before you need it.
