---
title: "Troubleshooting"
external: [max_locks_per_transaction, pg_locks, pg_stat_activity, pg_cancel_backend]
---

# Troubleshooting

Symptoms, their causes and the fix. Start with [Before anything else](alerts/index.md#before-anything-else): `/readyz`
and `task_health` answer most of these.

## A network is left out at start {#left-out}

`/readyz` answers `degraded`, and its `chains` check names the network and why to a key that holds `admin:metrics`
([Before anything else](alerts/index.md#before-anything-else)); the log's `chain did not compose` line holds the full
text. The usual causes:

- its node setting is empty, or its node serves another network ([What start checks](connect/nodes.md#start-checks));
- its node's plan lacks something the network needs, named in one plain line ([Nodes](connect/nodes.md));
- its seed is one every network refuses ([What a seed must be](security/custody.md#seed-rules));
- on Bitcoin, `BITCOIN_HISTORY_INDEX_URL` is empty, or the stored confirmation count is not above
  `BITCOIN_CANONICAL_MAX_REORG_DEPTH` ([Before anything else](alerts/index.md#before-anything-else)).

The rest of the install runs. Fix the cause and recreate the api; until then the api tries to compose the network
again in the background, and exits with code 75 once it does, so that it starts again with every network. A network
the database scanned before that no setting runs any more is under
[A network nothing runs](install/deploy.md#a-network-nothing-runs).

## A changed setting does nothing {#setting-not-applied}

`docker compose restart` and a plain `up -d` can keep the container's old environment. Recreate the service the
setting belongs to:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

Every setting is read once, at start.

## A network is halted {#halted}

Its page shows a red banner, or `/readyz` names a halt under `money_lanes` to an `admin:metrics` key. Two kinds:

- the scanner stopped on something it must not guess about: [Halted scanner](incidents/halted-scanner.md);
- the seed derives another treasury than the bound one:
  [A start on another seed halts the network](security/custody.md#a-start-on-another-seed-halts-the-network).

## A customer address is "Used before Fiatless" {#used-before}

Its address had activity before Fiatless handed it out: its seed was used before. Its new deposits are credited; it is
never swept automatically ([Addresses used before Fiatless](security/custody.md#reused-addresses)).

## Deposits are credited but not swept {#not-swept}

[DepositsNotSwept](alerts/sweeps.md#depositsnotswept) lists every cause in order: an address whose history is not
complete, Auto sweep off, a planner that found nothing worth sweeping, a sweep that waits or failed, a token that
refuses the transfer, and the rest.

## A payout waits {#payout-waits}

Its page says why. A payout waiting for a person is under
[PayoutWaitsForApproval](alerts/payouts.md#payoutwaitsforapproval); one held by **Hold sends** waits until the switch
is off; every other wait is under [WithdrawalsNotLeavingTheQueue](alerts/payouts.md#withdrawalsnotleavingthequeue).

## A webhook receiver refuses every delivery {#webhooks-refused}

The receiver checks signatures with a secret that is no longer the endpoint's: the secret was rotated, the endpoint
was registered again as a new one, or `WEBHOOK_SIGNING_KEY` changed. Give the receiver the current secret, then
replay ([WebhookDeliveriesFailing](alerts/webhooks.md#webhookdeliveriesfailing)).

## The console's session cookie is not Secure {#cookie-not-secure}

The proxy does not send `X-Forwarded-Proto: https` to the console, so the console sets no `Secure` flag and no
`Strict-Transport-Security` ([Signing in, and TLS](security/index.md#sign-in-and-tls)).

## A lane failing with `out of shared memory` {#out-of-shared-memory}

A task's `task_health.last_error`, or a line of the api's log, says `out of shared memory (SQLSTATE 53200)`; the
database server's own log adds a hint to increase `max_locks_per_transaction`. PostgreSQL keeps every session's locks
in one shared table, sized at server start by `max_locks_per_transaction` (default 64) times `max_connections` and the
server's other processes: at the defaults one transaction can hold about 14,900 before it fails. While the table is
full, every session that needs a lock fails, on every network; each lane retries at its next run and nothing is
half-written.

Fiatless keeps its own share small. A block or history write takes one lock per asset it pays an address that did not
request it, whatever the number of addresses, and a confirmation, a rewind or the arrivals pass takes at most 1,000
wallet locks, then locks the arrivals' incidents table instead. So find who holds the locks:

```sql
SELECT lock.pid, count(*) AS locks, session.usename, session.state,
       now() - session.xact_start AS open_for, left(session.query, 80) AS query
  FROM pg_locks AS lock
  JOIN pg_stat_activity AS session ON session.pid = lock.pid
 GROUP BY lock.pid, session.usename, session.state, session.xact_start, session.query
 ORDER BY locks DESC
 LIMIT 10;
```

End a session that should not be there with `SELECT pg_cancel_backend(<pid>)`. If the holders are the install's own
lanes, raise `max_locks_per_transaction` (256 holds four times as many) and restart the database server; on a managed
service, set it in the parameter group. A standby needs the same value as its primary or a higher one, or it refuses
queries.

## Questions {#faq}

**Can one install serve several merchants?** No. An install is one merchant: its API keys, ledger and webhooks are
that merchant's. Run an install per merchant.

**Can the api run as several replicas?** Yes. Each lane takes a lease, so replicas share the work and no step runs
twice; scrape each replica on its own ([ReplicaNotReady](alerts/readiness.md#replicanotready)), and run one database for
all of them. Not on a Tron plan read cheaply: each replica paces the account's credits on its own, so run one
([Small plans](connect/tron.md#small-plans)).

**Will a free public node do?** For a test network, while you try it. Never on mainnet: such nodes are rate-limited,
often pruned and untraced, and run by someone you have no agreement with ([Nodes](connect/nodes.md#trust-model)).

**How do I change a network's confirmations?** On the network's page in the console, **Confirmations**, **Change**. A
higher count also applies to the payments still confirming, a lower one only to new ones
([Confirmation depths](run/confirmation-depths.md)).

**How do I rotate a key?** Each secret's rotation is under [Compromise](incidents/compromise.md): an
[API key](incidents/compromise.md#api-key), the [webhook signing key](incidents/compromise.md#webhook-signing-key), a
[console account](incidents/compromise.md#console-account). A seed does not rotate in place
([A seed](incidents/compromise.md#seed)).
