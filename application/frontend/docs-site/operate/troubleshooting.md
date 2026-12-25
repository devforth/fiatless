---
title: "Troubleshooting"
---

# Troubleshooting

Start with [Before anything else](alerts/index.md#before-anything-else): `/readyz` and `task_health` answer most of
these.

## A network is left out at start {#left-out}

`/readyz` answers `degraded` and, to a key that holds `admin:metrics`, names the network and why. The usual causes:

- its node setting is empty, or its node serves another network or lacks something it needs
  ([What start checks](connect/nodes.md#start-checks));
- its seed is not one Fiatless accepts ([What a seed must be](security/custody.md#seed-rules));
- on Bitcoin, `BITCOIN_HISTORY_INDEX_URL` is empty, or the confirmation count is not above
  `BITCOIN_CANONICAL_MAX_REORG_DEPTH`.

The other networks run. Fix the cause and [recreate the `api`](install/configuration.md#apply-a-change). For a network
you no longer run, see [A network nothing runs](install/deploy.md#a-network-nothing-runs).

## A changed setting does nothing {#setting-not-applied}

A `restart` keeps the container's old environment, and a plain `up -d` misses a changed secret file. Force a new
container:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

## A network is halted {#halted}

- The scanner stopped on something it must not guess about: [Halted scanner](incidents/halted-scanner.md).
- The seed is not the one the network was bound to:
  [A start on another seed halts the network](security/custody.md#a-start-on-another-seed-halts-the-network).

## Money does not move {#money-waits}

- **Deposits are credited but not swept:** [DepositsNotSwept](alerts/sweeps.md#depositsnotswept).
- **An address says Used before Fiatless:** it is credited, but never swept by itself
  ([Addresses used before Fiatless](security/custody.md#reused-addresses)).
- **A payout waits:** its page says why. See [PayoutWaitsForApproval](alerts/payouts.md#payoutwaitsforapproval) and
  [WithdrawalsNotLeavingTheQueue](alerts/payouts.md#withdrawalsnotleavingthequeue).

## A webhook receiver refuses every delivery {#webhooks-refused}

It checks with an old secret: the endpoint's secret was rotated, the endpoint was registered again, or
`WEBHOOK_SIGNING_KEY` changed. Rotate the secret, give the receiver the new one, then replay
([WebhookDeliveriesFailing](alerts/webhooks.md#webhookdeliveriesfailing)).

## The console's session cookie is not Secure {#cookie-not-secure}

The proxy does not send `X-Forwarded-Proto: https` ([Signing in, and TLS](security/index.md#sign-in-and-tls)).

## Questions {#faq}

**Can one install serve several merchants?** No. Its API keys, ledger and webhooks are one merchant's. Run an install
for each.

**Can the api run as several replicas?** Yes, on one database: they share the work, and nothing runs twice. On a small
Tron plan run one, since each replica spends the plan's credits on its own ([Small plans](connect/tron.md#small-plans)).

**Will a free public node do?** For a test network. Never on mainnet ([Nodes](connect/nodes.md#trust-model)).

**How do I change a network's confirmations?** On its page in the console
([Confirmation depths](run/confirmation-depths.md)).

**How do I replace a key?** See [Change a secret](connect/secrets.md#rotate). If it leaked, see
[Compromise](incidents/compromise.md).
